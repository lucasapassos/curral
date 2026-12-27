"""Synthetic cgroup v2 and network snapshots for the local Podman sampler."""

import subprocess
import unittest
from unittest.mock import patch

from isolated_stats import delta, sample


def snapshot(cpu=300, throttled=10, oom=0, peak=4096, eth0_rx=40, eth1_rx=3):
    return f"""/sys/fs/cgroup/cpu.stat
usage_usec {cpu}
user_usec 150
system_usec 150
nr_periods 18
nr_throttled {throttled}
throttled_usec {throttled * 4}
/sys/fs/cgroup/cpu.max
100000 50000
/sys/fs/cgroup/memory.max
134217728
/sys/fs/cgroup/memory.swap.max
0
/sys/fs/cgroup/memory.peak
{peak}
/sys/fs/cgroup/memory.events
low 0
high 0
max 0
oom {oom}
oom_kill {oom}
oom_group_kill 0
/proc/net/dev
Inter-|   Receive                                                |  Transmit
 face |bytes packets errs drop fifo frame compressed multicast|bytes packets errs drop fifo colls carrier compressed
    lo: 1000 1 0 0 0 0 0 0 2000 1 0 0 0 0 0 0
  eth0: {eth0_rx} 4 0 0 0 0 0 0 25 3 0 0 0 0 0 0
  eth1: {eth1_rx} 1 0 0 0 0 0 0 7 1 0 0 0 0 0 0
"""


class IsolatedStatsTest(unittest.TestCase):
    def read(self, output, container="isolated-1"):
        completed = subprocess.CompletedProcess([], 0, stdout=output, stderr="")
        with patch("isolated_stats.subprocess.run", return_value=completed) as run:
            result = sample(container, 2, 128)
        run.assert_called_once()
        return result, run.call_args

    def test_sample_uses_one_local_exec_and_reads_all_paths(self):
        name = "worker; printf unexpected"
        result, call = self.read(snapshot(), name)
        command = call.args[0]
        self.assertEqual(command[:6], ["podman", "--remote=false", "exec", "--", name, "awk"])
        self.assertEqual(command[7:], [
            "/sys/fs/cgroup/cpu.stat",
            "/sys/fs/cgroup/cpu.max",
            "/sys/fs/cgroup/memory.max",
            "/sys/fs/cgroup/memory.swap.max",
            "/sys/fs/cgroup/memory.peak",
            "/sys/fs/cgroup/memory.events",
            "/proc/net/dev",
        ])
        self.assertFalse(call.kwargs.get("shell", False))
        self.assertTrue(call.kwargs["check"])
        self.assertEqual(result["rx_bytes"], 43)
        self.assertEqual(result["tx_bytes"], 32)
        self.assertNotIn("rx_bytes:lo", result)

    def test_interval_counters_and_final_lifetime_peak(self):
        before, _ = self.read(snapshot())
        output = snapshot(cpu=420, throttled=13, oom=1, peak=8192, eth0_rx=49, eth1_rx=10)
        output = output.replace("nr_periods 18", "nr_periods 21").replace(" 25 3 ", " 31 3 ")
        after, _ = self.read(output)
        self.assertEqual(delta(before, after), {
            "cpu_usage_usec": 120,
            "cpu_nr_periods": 3,
            "cpu_nr_throttled": 3,
            "cpu_throttled_usec": 12,
            "oom": 1,
            "oom_kill": 1,
            "rx_bytes": 16,
            "tx_bytes": 6,
            "memory_peak_bytes": 8192,
        })

    def test_only_loopback_yields_zero_network_bytes(self):
        output = "\n".join(line for line in snapshot().splitlines() if not line.startswith("  eth"))
        result, _ = self.read(output)
        self.assertEqual((result["rx_bytes"], result["tx_bytes"]), (0, 0))

    def test_rejects_wrong_or_unlimited_limits_and_invalid_counters(self):
        replacements = (
            ("100000 50000", "max 50000", "cpu.max"),
            ("100000 50000", "100001 50000", "cpu.max"),
            ("100000 50000", "0 0", "cpu.max"),
            ("134217728", "max", "memory.max"),
            ("134217728", "134217727", "memory.max"),
            ("memory.swap.max\n0", "memory.swap.max\n1", "memory.swap.max"),
            ("memory.swap.max\n0", "memory.swap.max\nmax", "memory.swap.max"),
            ("usage_usec 300", "usage_usec -1", "cpu.stat"),
            ("usage_usec 300", "usage_usec 300\nusage_usec 301", "cpu.stat"),
            ("oom_kill 0\n", "", "memory.events"),
            ("memory.peak\n4096", "memory.peak\n", "memory.peak"),
            ("eth1: 3", "eth1: invalid", "/proc/net/dev"),
            ("eth1: 3", "eth0: 3", "/proc/net/dev"),
        )
        for old, new, source in replacements:
            with self.subTest(old=old, replacement=new), self.assertRaisesRegex(ValueError, source):
                self.read(snapshot().replace(old, new))

    def test_detects_decreases_even_when_total_network_traffic_rises(self):
        before, _ = self.read(snapshot(oom=1))
        for output, key in (
            (snapshot(cpu=299, oom=1), "cpu_usage_usec"),
            (snapshot(throttled=9, oom=1), "cpu_nr_throttled"),
            (snapshot(oom=0), "oom"),
            (snapshot(oom=1, peak=4095), "memory_peak_bytes"),
            (snapshot(oom=1, eth0_rx=90, eth1_rx=2), "rx_bytes:eth1"),
        ):
            with self.subTest(key=key), self.assertRaisesRegex(ValueError, key):
                after, _ = self.read(output)
                delta(before, after)

    def test_rejects_interface_changes_and_invalid_samples(self):
        before, _ = self.read(snapshot())
        after, _ = self.read(snapshot().replace("eth1", "eth2"))
        with self.assertRaisesRegex(ValueError, "interfaces changed"):
            delta(before, after)
        with self.assertRaisesRegex(ValueError, "invalid sample counter"):
            delta(before, dict(before, oom=True))
        with self.assertRaisesRegex(ValueError, "disagrees with interface counters"):
            delta(before, dict(before, rx_bytes=100))

    def test_exec_error_becomes_runtime_error(self):
        error = subprocess.CalledProcessError(127, [], stderr="awk missing")
        with patch("isolated_stats.subprocess.run", side_effect=error):
            with self.assertRaisesRegex(RuntimeError, "awk missing"):
                sample("isolated-1", 2, 128)
