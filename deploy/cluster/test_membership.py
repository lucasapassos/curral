import contextlib
from decimal import Decimal
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

if __package__:
    from . import membership as m
else:
    import membership as m


START = Decimal("1700000000.125")


def sample(gen, ready=0, active=0, boot=START):
    return gen, {"a": ready, "b": 1}, {"a": active, "b": 0}, boot


class Contracts(unittest.TestCase):
    def test_inventory(self):
        self.assertEqual(m.decode(b'{"generation":1,"workers":[]}'), (1, {}))
        for data in [
            b'{"workers":[]}', b'{"generation":1}', b'{"generation":1,"workers":null}',
            b'{"generation":1,"generation":2,"workers":[]}',
            b'{"generation":1,"workers":[],"workers":[]}',
            b'{"generation":1,"workers":[],"extra":0}',
            b'{"generation":1,"workers":[]}{}', b" " * (m.MAX_BYTES + 1),
            *[json.dumps(dict(generation=n, workers=[])).encode()
              for n in (True, 0, -1, 1.0, "1", m.MAX_GENERATION + 1)],
            *[json.dumps(dict(generation=1, workers=items)).encode() for items in (
                [None], ["a=https://x:1", "b=https://X:01"],
                ["a=https://x:1", "a=https://x:2"],
                [f"w{i}=https://x:{i+1}" for i in range(1025)])],
        ]:
            with self.assertRaises(m.Error):
                m.decode(data)

    def test_origin_and_id(self):
        self.assertEqual(m.entry("a:b=https://DNS-1.test:0443"), ("a:b", "https://dns-1.test:443"))
        for name in ("", "a b", "a\n", "é", "a=b", "x" * 254):
            with self.assertRaises(m.Error):
                m.worker_id(name)
        for host in ("1.2.3.4", "[::1]", "a.", ".a", "a..b", "a_b", "-x", "x-",
                     "a" * 64, "abc." * 63 + "abc", "user:secret@host", "a\tb"):
            with self.assertRaises(m.Error):
                m.entry(f"a=https://{host}:1")
        for origin in ("http://x:1", "https://x", "https://x:0", "https://x:65536",
                       "https://x:+1", "https://x:1/", "https://x:1?", "https://x:1#"):
            with self.assertRaises(m.Error):
                m.entry("a=" + origin)

    def test_metrics_exactness_and_escaping(self):
        name = 'a"\\b'
        label = '{worker=' + json.dumps(name) + '}'
        lines = [f"{m.GEN} 9.007199254740991e+15", f"{m.READY}{label} 0", f"{m.ACTIVE}{label} 0"]
        body = ("\n".join(lines) + "\n").encode()
        expected = (m.MAX_GENERATION, {name: 0}, {name: 0})
        self.assertEqual(m.parse_metrics(body), (*expected, None))
        start = b"process_start_time_seconds 1.700000000125e+09\n"
        self.assertEqual(m.parse_metrics(body + start), (*expected, START))
        for extra in (start * 2, b"process_start_time_seconds 0\n",
                      b"process_start_time_seconds NaN\n"):
            with self.assertRaises(m.Error):
                m.parse_metrics(body + extra)
        for bad in (body + body, body[:-1], body.splitlines(True)[0],
                    body.replace(b" 0\n", b" NaN\n"), body.replace(b" 0\n", b" 1e-90\n"),
                    body.replace(b" 0\n", b" 0 123\n"), body.replace(b"991e", b"992e"),
                    body.replace(m.ACTIVE.encode(), b"other")):
            with self.assertRaises(m.Error):
                m.parse_metrics(bad)


class Workflow(unittest.TestCase):
    def setUp(self):
        root = tempfile.TemporaryDirectory()
        self.addCleanup(root.cleanup)
        self.path = Path(root.name) / "inventory"
        self.drain = self.path.with_name("inventory.drain.json")
        self.out = io.StringIO()
        self.assertEqual(self.cli("init"), 0)

    def cli(self, *args):
        with contextlib.redirect_stdout(self.out), contextlib.redirect_stderr(self.out):
            return m.main(["--worker-file", str(self.path), *args])

    def seed(self):
        self.path.write_text('{"generation":4,"workers":["a=https://a:1","b=https://b:2"]}')

    def test_exclusive_init_lock_and_symlink(self):
        self.assertEqual(self.cli("init"), 1)
        self.assertEqual(self.path.stat().st_mode & 0o777, 0o600)
        with m.locked(self.path):
            self.assertEqual(self.cli("remove", "a"), 1)
            self.assertIn("busy", self.out.getvalue())
        target = self.path.rename(self.path.with_suffix(".old"))
        self.path.symlink_to(target)
        self.assertEqual(self.cli("status"), 1)
        self.assertEqual(m.read(target), (1, {}))

    def test_add_status_and_rename_failure(self):
        with patch.object(m, "scrape", side_effect=[sample(1), sample(2, 1), sample(2, 1)]):
            self.assertEqual(self.cli("add", "a=https://A:01"), 0)
            self.assertEqual(self.cli("status"), 0)
        self.assertIn('"a" desired=1 ready=1 active=0', self.out.getvalue())
        with patch.object(m, "scrape", return_value=sample(2, 1)), \
                patch.object(m.os, "replace", side_effect=OSError("secret")):
            self.assertEqual(self.cli("remove", "a"), 1)
        self.assertEqual(m.read(self.path), (2, {"a": "https://a:1"}))
        self.assertEqual(list(self.path.parent.iterdir()), [self.path])
        self.assertNotIn("secret", self.out.getvalue())

    def test_reject_before_publication(self):
        with patch.object(m, "scrape", return_value=sample(1)):
            self.assertEqual(self.cli("add", "c=https://c:1"), 1)
            self.assertEqual(self.cli("add", "a=https://secret@c:1"), 1)
            self.assertEqual(self.cli("remove", "a"), 1)
        self.assertNotIn("secret", self.out.getvalue())
        self.assertEqual(m.read(self.path), (1, {}))

    @patch.object(m.time, "sleep")
    def test_drain_requires_second_scrape_and_both_zeros(self, sleep):
        self.seed()
        sequence = [sample(4, 1), sample(4), sample(5), TimeoutError(),
                    sample(5), sample(5, 1), sample(5, 0, 1), sample(5)]
        with patch.object(m, "scrape", side_effect=sequence) as scrape:
            self.assertEqual(self.cli("remove", "a"), 0)
            self.assertEqual(scrape.call_count, len(sequence))
        self.assertEqual(m.read(self.path), (5, {"b": "https://b:2"}))
        self.assertIn("Drain confirmed", self.out.getvalue())

    def test_timeout_then_resume_without_republishing(self):
        self.seed()
        now = [0]

        def advance(seconds):
            now[0] += seconds

        with patch.object(m.time, "monotonic", side_effect=lambda: now[0]), \
                patch.object(m.time, "sleep", side_effect=advance), \
                patch.object(m, "scrape", side_effect=[sample(4), sample(5)]):
            self.assertEqual(self.cli("--timeout", "1", "remove", "a"), 1)
        self.assertNotIn("Drain confirmed", self.out.getvalue())
        self.assertEqual(m.read(self.path)[0], 5)
        self.assertEqual(self.drain.stat().st_mode & 0o777, 0o600)
        self.assertEqual(m.load_drain(self.drain, 5, "a"), START)
        with patch.object(m, "scrape", side_effect=[sample(5, boot=START + 1), sample(5, boot=None)]):
            self.assertEqual(self.cli("remove", "a", "--resume", "5"), 1)
            self.assertEqual(self.cli("remove", "a", "--resume", "5"), 1)
        with patch.object(m.time, "sleep"), patch.object(m, "scrape", side_effect=[
                sample(5), sample(6), sample(5), sample(5)]):
            self.assertEqual(self.cli("remove", "a", "--resume", "4"), 1)
            self.assertEqual(self.cli("remove", "a", "--resume", "5"), 1)
            self.assertNotIn("Drain confirmed", self.out.getvalue())
            self.assertEqual(self.cli("remove", "a", "--resume", "5"), 0)
        self.assertEqual(m.read(self.path)[0], 5)

    @patch.object(m.time, "sleep")
    def test_restart_before_or_after_ack(self, sleep):
        for boot in (None, START + Decimal("0.001")):
            for ack in ([], [sample(5)]):
                self.seed()
                sequence = [sample(4), *ack, sample(5, boot=boot)]
                with patch.object(m, "scrape", side_effect=sequence):
                    self.assertEqual(self.cli("remove", "a"), 1)
                self.assertEqual(m.read(self.path)[0], 5)
                self.assertNotIn("Drain confirmed", self.out.getvalue())

    def test_missing_boot_blocks_publication(self):
        self.seed()
        with patch.object(m, "scrape", return_value=sample(4, boot=None)):
            self.assertEqual(self.cli("remove", "a"), 1)
        self.assertEqual(m.read(self.path)[0], 4)
        self.assertFalse(self.drain.exists())

    def test_record_precedes_inventory_and_cannot_authorize_another_removal(self):
        self.seed()
        with patch.object(m, "scrape", return_value=sample(4)), \
                patch.object(m, "publish", side_effect=OSError()):
            self.assertEqual(self.cli("remove", "a"), 1)
        self.assertEqual(m.read(self.path)[0], 4)
        self.assertEqual(m.load_drain(self.drain, 5, "a"), START)
        with patch.object(m, "scrape") as scrape:
            for name in ("a", "c"):
                self.assertEqual(self.cli("remove", name, "--resume", "4"), 1)
            self.path.write_text('{"generation":5,"workers":[]}')
            self.assertEqual(self.cli("remove", "c", "--resume", "5"), 1)
            self.drain.chmod(0o644)
            self.assertEqual(self.cli("remove", "a", "--resume", "5"), 1)
            self.drain.unlink()
            self.assertEqual(self.cli("remove", "a", "--resume", "5"), 1)
            scrape.assert_not_called()


if __name__ == "__main__":
    unittest.main()
