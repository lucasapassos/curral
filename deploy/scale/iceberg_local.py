#!/usr/bin/env python3
"""Read two synthetic Iceberg snapshots through a loopback-only catalog and object service."""

from collections import Counter
from contextlib import contextmanager
from hashlib import sha256
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from io import BytesIO
import json
from pathlib import Path
import secrets
from tempfile import TemporaryDirectory
from threading import Lock, Thread
from time import monotonic

import duckdb
import pyarrow as pa
from pyiceberg.catalog.noop import NoopCatalog
from pyiceberg.catalog.sql import SqlCatalog
from pyiceberg.io import FileIO, InputFile
from pyiceberg.table import StaticTable
from pyiceberg.table.metadata import TableMetadataUtil


LOAD = "/v1/namespaces/demo/tables/orders"
MAX_BYTES = 8 << 20


def object_path(location):
    # References from manifests must never select a filesystem path or host.
    return "/objects/" + sha256(location.encode()).hexdigest()


@contextmanager
def reader_service():
    token = "Bearer " + secrets.token_urlsafe()
    allowed = {}

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_GET(self):
            if self.headers.get("Authorization") != token:
                self.send_error(403)
                return
            data = allowed.get(self.path)
            if data is None:
                self.send_error(404)
                return
            self.send_response(200)
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

    service = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = Thread(target=service.serve_forever, daemon=True)
    thread.start()
    try:
        yield allowed, Reader(service.server_port, token)
    finally:
        service.shutdown()
        service.server_close()
        thread.join()


class Blob(InputFile):
    def __init__(self, location, data):
        super().__init__(location)
        self.data = data

    def __len__(self):
        return len(self.data)

    def exists(self):
        return True

    def open(self, seekable=True):
        return BytesIO(self.data)


class Reader(FileIO):
    def __init__(self, port, token):
        super().__init__({})
        self.port = port
        self.token = token
        self.stats = Counter()
        self.lock = Lock()
        self.table = None
        self.until = 0

    def fetch(self, path, token=None):
        conn = HTTPConnection("127.0.0.1", self.port, timeout=5)
        try:
            conn.request("GET", path, headers={"Authorization": self.token if token is None else token})
            response = conn.getresponse()
            if response.status != 200:
                raise PermissionError(response.status)
            data = response.read(MAX_BYTES + 1)
            if len(data) > MAX_BYTES or len(data) != int(response.getheader("Content-Length")):
                raise ValueError("bad object size")
            with self.lock:
                self.stats["catalog_gets" if path == LOAD else "object_gets"] += 1
                self.stats["payload_bytes"] += len(data)
            return data
        finally:
            conn.close()

    def new_input(self, location):
        return Blob(location, self.fetch(object_path(location)))

    def new_output(self, location):
        raise PermissionError("read only")

    def delete(self, location):
        raise PermissionError("read only")

    def load(self, now, ttl):
        if self.table is None or now >= self.until:
            answer = json.loads(self.fetch(LOAD))
            self.table = StaticTable(identifier=("demo", "orders"), io=self,
                                     metadata=TableMetadataUtil.parse_obj(answer["metadata"]),
                                     metadata_location=answer["metadata-location"], catalog=NoopCatalog("read"))
            self.until = now + ttl
        return self.table


def publish(table, warehouse, allowed):
    for path in warehouse.rglob("*"):
        if path.is_file() and path.suffix in (".avro", ".parquet"):
            allowed[object_path(path.as_uri())] = path.read_bytes()
    allowed[LOAD] = json.dumps({"metadata-location": table.metadata_location,
                               "metadata": table.metadata.model_dump(mode="json", by_alias=True,
                                                                     exclude_none=True)}).encode()
    return table.current_snapshot().snapshot_id


def exercise(root):
    warehouse = root / "lake"
    catalog = SqlCatalog("fixture", uri="sqlite:///:memory:", warehouse=warehouse.as_uri())
    catalog.create_namespace("demo")
    batch = pa.table({"amount": range(10000), "hidden": ["private"] * 10000})
    table = catalog.create_table("demo.orders", schema=batch.schema)
    table.append(batch)
    with reader_service() as (allowed, reader), duckdb.connect(config={"enable_external_access": False}) as db:
        first = publish(table, warehouse, allowed)
        for path, key in [(LOAD, "wrong"), ("/unlisted", None)]:
            try:
                reader.fetch(path, key)
            except PermissionError:
                continue
            raise RuntimeError("accepted an unauthorized read")

        def measure(name, now, expected_id, expected_sum):
            # Simulated cache time makes both sides of the exact expiry deterministic.
            reader.stats.clear()
            start = monotonic()
            current = reader.load(now, ttl=5)
            version = current.current_snapshot().snapshot_id
            if version != expected_id:
                raise RuntimeError("snapshot mismatch")
            projected = current.scan(snapshot_id=version, selected_fields=("amount",)).to_arrow()
            if projected.column_names != ["amount"]:
                raise RuntimeError("unexpected projection")
            db.register("orders", projected)
            try:
                [(value,)] = db.execute("SELECT sum(amount) FROM orders").fetchall()
            finally:
                db.unregister("orders")
            if value != expected_sum or reader.stats["object_gets"] == 0:
                raise RuntimeError("invalid result or missing object reads")
            gets = reader.stats["catalog_gets"]
            if gets != int(name != "cached"):
                raise RuntimeError("unexpected catalog request count")
            print(json.dumps(dict(mode=name, snapshot_id=str(version), total=value,
                                  catalog_gets=gets, object_gets=reader.stats["object_gets"],
                                  payload_bytes=reader.stats["payload_bytes"],
                                  elapsed_ms=round((monotonic() - start) * 1000, 2))))

        measure("cold", 0, first, 49995000)
        table.append(batch)
        second = publish(table, warehouse, allowed)
        if second == first:
            raise RuntimeError("expected a second snapshot")
        measure("cached", 4, first, 49995000)
        measure("expired", 5, second, 99990000)


if __name__ == "__main__":
    with TemporaryDirectory(prefix="curral-iceberg-") as tmp:
        exercise(Path(tmp).resolve())
