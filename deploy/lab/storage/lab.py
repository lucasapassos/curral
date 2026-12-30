"""Disposable MinIO, Iceberg and DuckDB storage exercise."""

import hashlib
import json
import os
import platform
import secrets
import signal
import subprocess
import sys
import tempfile
import time
from contextlib import contextmanager
from pathlib import Path
from urllib.error import URLError
from urllib.request import ProxyHandler, build_opener

import duckdb
import numpy as np
import pyarrow as pa
import pyarrow.fs as fs
import pyarrow.parquet as pq
from pyiceberg import __version__ as iceberg_version
from pyiceberg.catalog.sql import SqlCatalog
from pyiceberg.io.pyarrow import schema_to_pyarrow
from pyiceberg.schema import Schema
from pyiceberg.types import FixedType, IntegerType, LongType, NestedField


# Chainguard's MinIO server, pinned to the platform manifest (not a mutable tag).
IMAGE_DIGESTS = {
    "x86_64": "sha256:6b79ebb3c4dfffb0c2419c602eeda71a72a8572c8797e0441b2ddd8897928e73",
    "aarch64": "sha256:2d0c2c2a8c1387bf543fb4cf4744a7fa1a33c72bf78cbe7d01b312d4470ef31c",
}
BUCKET = "curral-storage-lab"
TABLE = "lab.orders"
PAYLOAD_BYTES = 4096
BATCH_ROWS = 8192
SEED = 416
SCHEMA = Schema(
    NestedField(1, "order_id", LongType(), required=True),
    NestedField(2, "tenant_id", IntegerType(), required=True),
    NestedField(3, "amount_cents", LongType(), required=True),
    NestedField(4, "payload", FixedType(PAYLOAD_BYTES), required=True),
)
HTTP = build_opener(ProxyHandler({}))


class LabError(Exception):
    pass


def require(condition, message):
    if not condition:
        raise LabError(message)


class MinIO:
    def __init__(self, work):
        digest = IMAGE_DIGESTS.get(platform.machine())
        require(digest is not None, "Arquitetura sem imagem MinIO fixada.")
        self.image = f"cgr.dev/chainguard/minio@{digest}"
        self.work = work
        self.cidfile = work / "minio.cid"
        self.name = f"curral-storage-{work.name.rsplit('.', 1)[-1].lower()}"
        self.access_key = f"lab-{secrets.token_hex(8)}"
        self.secret_key = secrets.token_hex(24)
        self.env = os.environ | {
            "MINIO_ROOT_USER": self.access_key,
            "MINIO_ROOT_PASSWORD": self.secret_key,
        }
        self.command = [
            "podman", "--root", str(work / "podman-root"), "--runroot", str(work / "podman-run"),
            "--tmpdir", str(work / "podman-tmp"), "--storage-driver", "vfs",
        ]

    def podman(self, *args, timeout=30):
        run = subprocess.run(
            [*self.command, *args], env=self.env, capture_output=True, text=True, timeout=timeout
        )
        if run.returncode:
            raise LabError(f"Podman {args[0]} ({run.returncode}): {run.stderr.strip()}")
        return run.stdout.strip()

    def create(self):
        (self.work / "podman-tmp").mkdir()
        rootless = self.podman("info", "--format", "{{.Host.Security.Rootless}}")
        require(rootless == "true", "O Podman deve operar em modo rootless.")
        authfile = self.work / "auth.json"
        authfile.write_text('{"auths":{}}\n')
        self.podman("pull", "--authfile", str(authfile), self.image, timeout=300)
        data = self.work / "minio-data"
        data.mkdir()
        self.podman(
            "run", "--detach", "--pull=never", "--name", self.name, "--user=0:0", "--cidfile", str(self.cidfile),
            "--publish", "127.0.0.1::9000", "--volume", f"{data}:/data:Z",
            "--env", "MINIO_ROOT_USER", "--env", "MINIO_ROOT_PASSWORD",
            self.image, "server", "/data", "--address", ":9000",
        )
        return self.ready()

    def ready(self):
        endpoint = self.podman("port", self.name, "9000/tcp")
        host, colon, port = endpoint.partition(":")
        require(host == "127.0.0.1" and colon and port.isdecimal(), "A porta S3 deve estar em 127.0.0.1.")
        deadline = time.monotonic() + 45
        while time.monotonic() < deadline:
            try:
                with HTTP.open(f"http://{endpoint}/minio/health/ready", timeout=2) as response:
                    if response.status == 200:
                        return endpoint
            except OSError:
                time.sleep(0.25)
        logs = self.podman("logs", "--tail=15", self.name)
        raise LabError(f"MinIO indisponível após a inicialização: {logs}")

    def stop(self):
        self.podman("kill", "--signal=KILL", self.name)
        exit_code = self.podman("wait", self.name)
        require(exit_code == "137", f"Estado inesperado após SIGKILL: {exit_code}")
        return 137

    def restart(self):
        self.podman("start", self.name)
        return self.ready()

    def remove(self):
        if (self.work / "podman-root").is_dir():
            self.podman("rm", "--force", "--ignore", self.name)
            require(not self.podman("ps", "--all", "--quiet"), "Ainda existem contêineres no storage isolado.")
            self.cidfile.unlink(missing_ok=True)

    def catalog(self, endpoint):
        return SqlCatalog(
            "storage-lab",
            uri=f"sqlite:///{self.work / 'catalog.sqlite'}",
            warehouse=f"s3://{BUCKET}/warehouse",
            **{
                "py-io-impl": "pyiceberg.io.pyarrow.PyArrowFileIO",
                "s3.endpoint": f"http://{endpoint}",
                "s3.region": "us-east-1",
                "s3.access-key-id": self.access_key,
                "s3.secret-access-key": self.secret_key,
                "s3.connect-timeout": "2",
            },
        )

    def filesystem(self, endpoint):
        return fs.S3FileSystem(
            access_key=self.access_key, secret_key=self.secret_key, region="us-east-1",
            endpoint_override=endpoint, scheme="http", allow_bucket_creation=True,
            background_writes=False, retry_strategy=fs.AwsStandardS3RetryStrategy(max_attempts=2),
        )

    def configure_duckdb(self, db, endpoint, extension_dir):
        db.execute("SET extension_directory = ?", [str(extension_dir)])
        db.execute("LOAD httpfs")
        db.execute("SET http_retries = 0")
        db.execute("SET http_timeout = 5")
        # Endpoint and credentials originate exclusively from this lab.
        db.execute(f"""
            CREATE TEMP SECRET storage_lab (
                TYPE s3, KEY_ID '{self.access_key}', SECRET '{self.secret_key}',
                REGION 'us-east-1', ENDPOINT '{endpoint}', URL_STYLE 'path',
                USE_SSL false, SCOPE 's3://{BUCKET}/'
            )
        """)

    def redact(self, error):
        return str(error).replace(self.access_key, "[oculto]").replace(self.secret_key, "[oculto]")


@contextmanager
def phase(result, name):
    result["stage"] = name
    print(name, flush=True)
    started = time.monotonic()
    try:
        yield
    finally:
        result["seconds"][name] = round(time.monotonic() - started, 3)


def connect(path=":memory:", *, read_only=False):
    return duckdb.connect(str(path), read_only=read_only, config={
        "threads": "2", "memory_limit": "1536MB", "temp_directory": str(Path.cwd() / "spill"),
        "max_temp_directory_size": "1GB", "preserve_insertion_order": "false",
    })


def install_httpfs(extension_dir):
    with connect() as db:
        db.execute("SET extension_directory = ?", [str(extension_dir)])
        db.execute("INSTALL httpfs FROM 'https://extensions.duckdb.org'")


def write_snapshot(table, s3, rng, start, end, generation):
    schema = schema_to_pyarrow(SCHEMA, include_field_ids=True)
    prefix = table.location().removeprefix("s3://")
    paths = []
    for first in range(start, end, BATCH_ROWS):
        last = min(first + BATCH_ROWS, end)
        ids = np.arange(first, last, dtype=np.int64)
        payload = pa.Array.from_buffers(pa.binary(PAYLOAD_BYTES), len(ids), [
            None, pa.py_buffer(rng.bytes(len(ids) * PAYLOAD_BYTES)),
        ])
        data = pa.Table.from_arrays([ids, (ids % 32).astype(np.int32), 100 + ids % 1000, payload], schema=schema)
        key = f"{prefix}/data/g{generation}-{first:012d}.parquet"
        with s3.open_output_stream(key) as file:
            pq.write_table(data, file, compression="NONE", use_dictionary=False,
                           write_statistics=["order_id", "tenant_id", "amount_cents"])
        paths.append(f"s3://{key}")
    table.add_files(paths, snapshot_properties={"lab-generation": str(generation)})
    return table.current_snapshot().snapshot_id


def plan(table, snapshot_id):
    files = [task.file for task in table.scan(snapshot_id=snapshot_id).plan_files()]
    return sorted(file.file_path for file in files), {
        "snapshot_id": snapshot_id,
        "data_files": len(files),
        "parquet_bytes": sum(file.file_size_in_bytes for file in files),
        "iceberg_rows": sum(file.record_count for file in files),
    }


def metrics(db, source, rows, params=()):
    aggregate = db.execute(f"""
        SELECT count(*), min(order_id), max(order_id), sum(amount_cents),
               sum(octet_length(payload)), sum(hash(payload)::HUGEINT)
        FROM {source}
    """, params).fetchone()
    threshold = max(0, rows - 1024)
    filtered = db.execute(f"""
        SELECT count(*), sum(amount_cents) FROM {source} WHERE tenant_id = 7 AND order_id >= ?
    """, [*params, threshold]).fetchone()
    cycles, remainder = divmod(rows, 1000)
    amount = 100 * rows + cycles * 499_500 + remainder * (remainder - 1) // 2
    require(aggregate[:5] == (rows, 0, rows - 1, amount, rows * PAYLOAD_BYTES), "Agregação divergente.")
    tenant_ids = [order for order in range(threshold, rows) if order % 32 == 7]
    require(filtered == (len(tenant_ids), sum(100 + order % 1000 for order in tenant_ids)), "Filtro divergente.")
    return dict(zip(("rows", "min_id", "max_id", "amount_cents", "payload_bytes", "payload_hash_sum"), aggregate)) | {
        "filter_min_order_id": threshold, "filter_tenant_id": 7,
        "filtered_rows": filtered[0], "filtered_amount_cents": filtered[1],
    }


def expect_failure(operation, exception_type):
    try:
        operation()
    except exception_type as error:
        return type(error).__name__
    raise LabError("A leitura remota deveria falhar durante a interrupção do MinIO.")


def fsync_directory(directory):
    fd = os.open(directory, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def verify_and_publish(staged, out, result):
    require(not staged.with_suffix(".duckdb.wal").exists(), "WAL encontrado após fechar o escritor.")
    with staged.open("rb") as file:
        digest = hashlib.file_digest(file, "sha256").hexdigest()
        os.fsync(file.fileno())
    staged.chmod(0o400)
    destination = out / f"sales-{digest}.duckdb"
    try:
        os.link(staged, destination)
    except FileExistsError:
        require(not destination.is_symlink() and destination.is_file() and destination.stat().st_mode & 0o777 == 0o400,
                "Já existe um destino incompatível para este digest.")
        with destination.open("rb") as file:
            require(hashlib.file_digest(file, "sha256").hexdigest() == digest, "Snapshot existente com digest divergente.")
    fsync_directory(out)
    result["publication"] = {
        "path": str(destination), "sha256": digest, "bytes": staged.stat().st_size,
        "database": "sales", "table": "main.orders", "mode": "0400", "read_only_verified": True,
    }


def exercise(minio, work, staged, result):
    target = result["target_payload_bytes"]
    rows = (target + PAYLOAD_BYTES - 1) // PAYLOAD_BYTES
    half = rows // 2
    ext = work / "duckdb-extensions"
    with phase(result, "minio_start"):
        endpoint = minio.create()
        result["minio"] = {"image": minio.image, "rootless": True, "initial_endpoint": endpoint}
    with phase(result, "dependencies_httpfs"):
        install_httpfs(ext)
    with phase(result, "iceberg_write"):
        rng = np.random.default_rng(SEED)
        s3 = minio.filesystem(endpoint)
        s3.create_dir(BUCKET)
        catalog = minio.catalog(endpoint)
        catalog.create_namespace("lab")
        table = catalog.create_table(TABLE, SCHEMA, properties={"write.metadata.metrics.column.payload": "none"})
        first = write_snapshot(table, s3, rng, 0, half, 1)
        second = write_snapshot(table, s3, rng, half, rows, 2)
        require(table.current_snapshot().parent_snapshot_id == first, "Encadeamento de snapshots divergente.")
        metadata = table.metadata_location
        catalog.engine.dispose()

    with phase(result, "duckdb_remote_and_materialize"):
        catalog = minio.catalog(endpoint)
        table = catalog.load_table(TABLE)
        old_paths, older = plan(table, first)
        current_paths, current = plan(table, second)
        require(older["iceberg_rows"] == half and current["iceberg_rows"] == rows, "Contagem Iceberg divergente.")
        require(current["parquet_bytes"] >= target, "O volume Parquet ficou abaixo do perfil solicitado.")
        require(current["snapshot_id"] == table.current_snapshot().snapshot_id and set(old_paths) < set(current_paths),
                "Arquivos Iceberg divergentes entre snapshots.")
        result["iceberg"] = {"metadata_location": metadata, "snapshots": [older, current]}
        with connect(staged) as db:
            minio.configure_duckdb(db, endpoint, ext)
            older["queries"] = metrics(db, "read_parquet(?)", half, [old_paths])
            current["queries"] = metrics(db, "read_parquet(?)", rows, [current_paths])
            # Avoid a single multi-GB transaction with large BLOB row groups.
            # This file stays private until every batch and invariant passes.
            with phase(result, "materialize_batches"):
                for start in range(0, len(current_paths), 8):
                    write = "INSERT INTO main.orders" if start else "CREATE TABLE main.orders AS"
                    db.execute(write + " SELECT * FROM read_parquet(?)", [current_paths[start:start + 8]])
                    db.execute("CHECKPOINT")
        catalog.engine.dispose()
        require(not staged.with_suffix(".duckdb.wal").exists(), "WAL encontrado após fechar o escritor.")

    with phase(result, "minio_outage"):
        exit_code = minio.stop()
        expect_failure(lambda: HTTP.open(f"http://{endpoint}/minio/health/ready", timeout=2).close(), URLError)
        catalog = minio.catalog(endpoint)
        try:
            iceberg_error = expect_failure(lambda: catalog.load_table(TABLE), OSError)
        finally:
            catalog.engine.dispose()
        with connect() as db:
            minio.configure_duckdb(db, endpoint, ext)
            duckdb_error = expect_failure(
                lambda: db.execute("SELECT count(*) FROM read_parquet(?)", [current_paths[:1]]).fetchone(),
                (duckdb.HTTPException, duckdb.IOException),
            )
        with connect(staged, read_only=True) as db:
            require(metrics(db, "main.orders", rows) == current["queries"], "O snapshot local divergiu durante a interrupção.")
        result["outage"] = {
            "signal": "SIGKILL", "container_exit_code": exit_code, "health_unreachable": True,
            "iceberg_error": iceberg_error, "duckdb_error": duckdb_error, "local_read_only_ok": True,
        }

    with phase(result, "minio_recovery"):
        endpoint = minio.restart()
        catalog = minio.catalog(endpoint)
        table = catalog.load_table(TABLE)
        require(table.metadata_location == metadata and table.current_snapshot().snapshot_id == second,
                "O catálogo recuperado aponta para outro snapshot.")
        require(plan(table, first)[0] == old_paths and plan(table, second)[0] == current_paths,
                "Os manifestos recuperados divergiram.")
        with connect() as db:
            minio.configure_duckdb(db, endpoint, ext)
            require(metrics(db, "read_parquet(?)", rows, [current_paths]) == current["queries"],
                    "Os dados remotos recuperados divergiram.")
        catalog.engine.dispose()
        result["recovery"] = {
            "endpoint": endpoint, "both_manifests_unchanged": True, "current_queries_unchanged": True,
        }


def serve(out, work, profile):
    result = {
        "status": "failed", "stage": "initialize", "profile_gb": profile, "seed": SEED,
        "target_payload_bytes": profile * 1_000_000_000, "seconds": {},
        "versions": {"duckdb": duckdb.__version__, "pyiceberg": iceberg_version,
                     "pyarrow": pa.__version__, "numpy": np.__version__},
    }
    minio = None
    try:
        minio = MinIO(work)
        with tempfile.TemporaryDirectory(prefix=".publish-", dir=out) as pending:
            staged = Path(pending) / "sales.duckdb"
            try:
                exercise(minio, work, staged, result)
            finally:
                try:
                    minio.remove()
                    result["container_removed"] = True
                except Exception as error:
                    result["container_removed"] = False
                    result["cleanup_error"] = minio.redact(error)
            require(result["container_removed"], "A remoção do contêiner falhou.")
            with phase(result, "publish"):
                verify_and_publish(staged, out, result)
        result.update(status="ok", stage="complete")
    except Exception as error:
        message = minio.redact(error) if minio else str(error)
        result["error"] = {"type": type(error).__name__, "message": message}
        print(f"{type(error).__name__}: {message}", file=sys.stderr)
    with tempfile.NamedTemporaryFile(mode="w", dir=out, prefix=".result.", delete=False) as report:
        json.dump(result, report, indent=2)
        report.write("\n")
        report.flush()
        os.fsync(report.fileno())
    os.replace(report.name, out / "result.json")
    fsync_directory(out)
    (work / "reported").touch()
    return 0 if result["status"] == "ok" else 1


def interrupted(signum, _frame):
    raise LabError(f"Laboratório interrompido pelo sinal {signum}.")


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, interrupted)
    signal.signal(signal.SIGINT, interrupted)
    raise SystemExit(serve(Path(sys.argv[1]), Path(sys.argv[2]), int(sys.argv[3])))
