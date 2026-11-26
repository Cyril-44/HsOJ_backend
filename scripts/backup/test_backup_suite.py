#!/usr/bin/env python3
"""End-to-end verification suite with mock Alist server, ephemeral PG18 cluster, and MinIO temp buckets."""

from __future__ import annotations

import hashlib
import http.server
import json
import os
import posixpath
import shutil
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse
from pathlib import Path
from typing import Any, Dict, Tuple

import boto3
from botocore.config import Config

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from alist_client import AlistClient, normalize_remote_path, parse_base_paths  # noqa: E402
from common import load_minio_config  # noqa: E402

PG_BIN = "/usr/lib/postgresql/18/bin"


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


class MockAlistState:
    def __init__(self, root_dir: Path) -> None:
        self.root_dir = root_dir
        self.root_dir.mkdir(parents=True, exist_ok=True)
        self.valid_tokens = {"static-test-token"}
        self.put_log: list[str] = []

    def fs_path(self, remote_path: str) -> Path:
        norm = normalize_remote_path(remote_path).lstrip("/")
        return self.root_dir / norm if norm else self.root_dir


class MockAlistHandler(http.server.BaseHTTPRequestHandler):
    state: MockAlistState

    def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
        return

    def _send_json(self, payload: Dict[str, Any], status: int = 200) -> None:
        raw = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def _read_json(self) -> Dict[str, Any]:
        length = int(self.headers.get("Content-Length") or "0")
        raw = self.rfile.read(length) if length else b"{}"
        return json.loads(raw.decode("utf-8"))

    def _check_auth(self) -> bool:
        tok = self.headers.get("Authorization", "")
        if tok in self.state.valid_tokens:
            return True
        self._send_json({"code": 401, "message": "unauthorized"}, status=401)
        return False

    def do_POST(self) -> None:  # noqa: N802
        if self.path == "/api/auth/login":
            body = self._read_json()
            if body.get("username") == "admin" and body.get("password") == "pass123":
                new_tok = f"jwt-{len(self.state.valid_tokens)}"
                self.state.valid_tokens.add(new_tok)
                self._send_json({"code": 200, "data": {"token": new_tok}})
            else:
                self._send_json({"code": 400, "message": "bad credentials"})
            return

        if not self._check_auth():
            return
        body = self._read_json()
        if self.path == "/api/fs/mkdir":
            p = self.state.fs_path(body["path"])
            p.mkdir(parents=True, exist_ok=True)
            self._send_json({"code": 200, "message": "success"})
            return

        if self.path == "/api/fs/get":
            remote = body["path"]
            p = self.state.fs_path(remote)
            if not p.exists():
                self._send_json({"code": 500, "message": "object not found"})
                return
            is_dir = p.is_dir()
            size = 0 if is_dir else p.stat().st_size
            raw_url = f"/raw{urllib.parse.quote(normalize_remote_path(remote), safe='/')}"
            self._send_json(
                {
                    "code": 200,
                    "data": {
                        "name": p.name,
                        "size": size,
                        "is_dir": is_dir,
                        "raw_url": raw_url,
                    },
                }
            )
            return

        if self.path == "/api/fs/list":
            p = self.state.fs_path(body["path"])
            if not p.is_dir():
                self._send_json({"code": 500, "message": "object not found"})
                return
            entries = sorted(p.iterdir(), key=lambda x: x.name)
            content = [
                {
                    "name": item.name,
                    "size": 0 if item.is_dir() else item.stat().st_size,
                    "is_dir": item.is_dir(),
                }
                for item in entries
            ]
            self._send_json({"code": 200, "data": {"content": content, "total": len(content)}})
            return

        if self.path == "/api/fs/remove":
            base = self.state.fs_path(body["dir"])
            for name in body.get("names") or []:
                target = base / name
                if target.is_dir():
                    shutil.rmtree(target)
                elif target.exists():
                    target.unlink()
            self._send_json({"code": 200, "message": "success"})
            return

        self._send_json({"code": 404, "message": "unknown endpoint"}, status=404)

    def do_PUT(self) -> None:  # noqa: N802
        if self.path != "/api/fs/put":
            self._send_json({"code": 404, "message": "not found"}, status=404)
            return
        if not self._check_auth():
            return
        file_path = urllib.parse.unquote(self.headers.get("File-Path", ""))
        length = int(self.headers.get("Content-Length") or "0")
        data = self.rfile.read(length)
        dst = self.state.fs_path(file_path)
        dst.parent.mkdir(parents=True, exist_ok=True)
        dst.write_bytes(data)
        self.state.put_log.append(normalize_remote_path(file_path))
        self._send_json({"code": 200, "message": "success"})

    def do_GET(self) -> None:  # noqa: N802
        if self.path.startswith("/raw/"):
            if not self._check_auth():
                return
            rel = urllib.parse.unquote(self.path[len("/raw") :])
            p = self.state.fs_path(rel)
            if not p.is_file():
                self.send_error(404)
                return
            data = p.read_bytes()
            self.send_response(200)
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)
            return
        self.send_error(404)


class ThreadedHTTPServer(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True


def start_mock_alist(root_dir: Path) -> Tuple[ThreadedHTTPServer, MockAlistState, str]:
    state = MockAlistState(root_dir)

    class BoundHandler(MockAlistHandler):
        pass

    BoundHandler.state = state
    port = free_port()
    srv = ThreadedHTTPServer(("127.0.0.1", port), BoundHandler)
    t = threading.Thread(target=srv.serve_forever, daemon=True)
    t.start()
    return srv, state, f"http://127.0.0.1:{port}"


def test_alist_client(base_url: str, tmp: Path) -> None:
    print("1/3 Testing AlistClient (path normalization, multi-target parse, auth refresh, PUT/GET/RM)...")
    assert normalize_remote_path("//BaiduNetDisk/a/b/") == "/BaiduNetDisk/a/b"
    assert normalize_remote_path("/") == "/"
    assert parse_base_paths({"ALIST_BASE_PATHS": "/BaiduNetDisk/x, //GoogleDrive/y/, /BaiduNetDisk/x"}) == [
        "/BaiduNetDisk/x",
        "/GoogleDrive/y",
    ]

    client = AlistClient(base_url, username="admin", password="pass123", base_path="/test-client")
    sample = tmp / "sample.bin"
    payload = b"hello-alist-stream-" * 256
    sample.write_bytes(payload)

    client.put_file(sample, "/test-client/sub/sample.bin")
    client._token = "expired-token"
    listed = client.list_dir("/test-client/sub")
    assert len(listed) == 1 and listed[0]["name"] == "sample.bin"

    dl = tmp / "sample-dl.bin"
    expected_sha = hashlib.sha256(payload).hexdigest()
    client.download_file("/test-client/sub/sample.bin", dl, expected_sha256=expected_sha)
    assert dl.read_bytes() == payload

    client.remove("/test-client", ["sub"])
    assert client.get_meta("/test-client/sub/sample.bin") is None
    print("  OK AlistClient")


def test_postgres_multi_target_lifecycle(base_url: str, state: MockAlistState, tmp: Path) -> None:
    print("2/3 Testing PostgreSQL 18 multi-target base + idle skip + WAL + primary-outage failover rebuild...")
    pg_work = tmp / "pg"
    src_data = pg_work / "src_data"
    src_sock = pg_work / "src_sock"
    wal_spool = pg_work / "wal_spool"
    wal_pending = pg_work / "wal_pending"
    state_file = pg_work / "pg-state.json"
    env_file = pg_work / "backup.env"
    dst_data = pg_work / "dst_data"
    dst_sock = pg_work / "dst_sock"
    restore_wal = pg_work / "restore_wal"

    for d in (src_data, src_sock, wal_spool, wal_pending, dst_sock):
        d.mkdir(parents=True, exist_ok=True)
        os.chmod(d, 0o700)

    src_port = free_port()
    dst_port = free_port()
    user = os.environ.get("USER") or "cyril"

    subprocess.run([f"{PG_BIN}/initdb", "-D", str(src_data), "-U", user, "--auth=trust"], check=True, stdout=subprocess.DEVNULL)
    arch_script = str(SCRIPT_DIR / "pg-archive-wal.sh")
    with open(src_data / "postgresql.conf", "a", encoding="utf-8") as cf:
        cf.write(
            f"\nport = {src_port}\n"
            f"unix_socket_directories = '{src_sock}'\n"
            f"listen_addresses = ''\n"
            f"wal_level = replica\n"
            f"archive_mode = on\n"
            f"archive_command = 'HSOJ_WAL_SPOOL_DIR={wal_spool} {arch_script} %p %f'\n"
            f"logging_collector = off\n"
        )

    subprocess.run([f"{PG_BIN}/pg_ctl", "-D", str(src_data), "-l", str(pg_work / "src.log"), "start"], check=True)
    try:
        subprocess.run([f"{PG_BIN}/createdb", "-h", str(src_sock), "-p", str(src_port), "-U", user, "hsoj"], check=True)
        subprocess.run(
            [
                f"{PG_BIN}/psql", "-h", str(src_sock), "-p", str(src_port), "-U", user, "-d", "hsoj",
                "-c", "CREATE TABLE items (id serial primary key, name text); INSERT INTO items(name) VALUES ('initial');",
            ],
            check=True,
            stdout=subprocess.DEVNULL,
        )

        env_file.write_text(
            f"ALIST_URL={base_url}\n"
            f"ALIST_TOKEN=static-test-token\n"
            f"ALIST_BASE_PATHS=/pg-target-a,/pg-target-b\n"
            f"PG_DB=hsoj\n",
            encoding="utf-8",
        )

        common_pg_args = [
            sys.executable, str(SCRIPT_DIR / "hsoj-pg-backup.py"),
            "--env-file", str(env_file),
            "--pg-host", str(src_sock),
            "--pg-port", str(src_port),
            "--pg-user", user,
            "--pg-run-as", "",
            "--pg-db", "hsoj",
            "--wal-spool", str(wal_spool),
            "--wal-pending-dir", str(wal_pending),
            "--state-file", str(state_file),
            "--lock-file", str(pg_work / "pg.lock"),
        ]

        # Run 1: aligned basebackup uploaded to BOTH targets
        puts_before = len(state.put_log)
        subprocess.run(common_pg_args, check=True)
        run1_puts = state.put_log[puts_before:]
        assert any(p.startswith("/pg-target-a/postgres/") and p.endswith("/base.tar.zst") for p in run1_puts)
        assert any(p.startswith("/pg-target-b/postgres/") and p.endswith("/base.tar.zst") for p in run1_puts)

        # Run 2: idle -> 0 uploads
        puts_before = len(state.put_log)
        res_skip = subprocess.run(common_pg_args, check=True, capture_output=True, text=True)
        assert len(state.put_log) == puts_before, f"Expected zero uploads on idle DB, got {state.put_log[puts_before:]}"
        assert "skipping upload" in res_skip.stdout or "skipping upload" in res_skip.stderr

        # Run 3: insert row -> WAL uploaded to BOTH targets
        subprocess.run(
            [f"{PG_BIN}/psql", "-h", str(src_sock), "-p", str(src_port), "-U", user, "-d", "hsoj", "-c", "INSERT INTO items(name) VALUES ('multi-target-wal');"],
            check=True,
            stdout=subprocess.DEVNULL,
        )
        puts_before = len(state.put_log)
        subprocess.run(common_pg_args, check=True)
        new_puts = state.put_log[puts_before:]
        assert any(p.startswith("/pg-target-a/postgres/") and "/wal/wal_" in p for p in new_puts)
        assert any(p.startswith("/pg-target-b/postgres/") and "/wal/wal_" in p for p in new_puts)

        # Simulate primary target outage by removing /pg-target-a completely
        shutil.rmtree(state.fs_path("/pg-target-a"))

        # Rebuild WITHOUT --alist-path -> automatically fails over to /pg-target-b
        subprocess.run(
            [
                sys.executable, str(SCRIPT_DIR / "hsoj-pg-restore.py"),
                "--env-file", str(env_file),
                "--mode", "rebuild",
                "--target", "latest",
                "--data-dir", str(dst_data),
                "--restore-wal-dir", str(restore_wal),
                "--no-service-control",
                "--yes",
            ],
            check=True,
        )

        with open(dst_data / "postgresql.auto.conf", "a", encoding="utf-8") as cf:
            cf.write(
                f"\nport = {dst_port}\n"
                f"unix_socket_directories = '{dst_sock}'\n"
                f"listen_addresses = ''\n"
                f"archive_mode = off\n"
                f"logging_collector = off\n"
            )
        subprocess.run([f"{PG_BIN}/pg_ctl", "-D", str(dst_data), "-l", str(pg_work / "dst.log"), "start"], check=True)
        try:
            for _ in range(60):
                chk = subprocess.run(
                    [f"{PG_BIN}/psql", "-h", str(dst_sock), "-p", str(dst_port), "-U", user, "-d", "hsoj", "-At", "-c", "SELECT pg_is_in_recovery();"],
                    capture_output=True,
                    text=True,
                )
                if chk.returncode == 0 and chk.stdout.strip() in ("f", "false"):
                    break
                time.sleep(0.3)
            else:
                dst_log = (pg_work / "dst.log").read_text(encoding="utf-8", errors="replace")
                raise AssertionError(f"Restored temp PostgreSQL did not promote.\n{dst_log}")

            rows = subprocess.check_output(
                [f"{PG_BIN}/psql", "-h", str(dst_sock), "-p", str(dst_port), "-U", user, "-d", "hsoj", "-At", "-c", "SELECT name FROM items ORDER BY id;"],
                text=True,
            ).strip().splitlines()
            assert rows == ["initial", "multi-target-wal"], f"Unexpected restored rows: {rows}"
            print(f"  OK PostgreSQL multi-target failover restore verified exact rows: {rows}")
        finally:
            subprocess.run([f"{PG_BIN}/pg_ctl", "-D", str(dst_data), "stop", "-m", "immediate"], check=False)
    finally:
        subprocess.run([f"{PG_BIN}/pg_ctl", "-D", str(src_data), "stop", "-m", "immediate"], check=False)


def test_minio_multi_target_lifecycle(base_url: str, state: MockAlistState, tmp: Path) -> None:
    print("3/3 Testing MinIO multi-target incremental backup, new-target backfill, and failover restore...")
    minio_cfg = load_minio_config({})
    s3 = boto3.client(
        "s3",
        endpoint_url=str(minio_cfg["endpoint_url"]),
        aws_access_key_id=str(minio_cfg["access_key"]),
        aws_secret_access_key=str(minio_cfg["secret_key"]),
        config=Config(signature_version="s3v4", s3={"addressing_style": "path"}),
    )

    stamp = str(int(time.time()))
    src_bucket = f"hsoj-bkp-test-src-{stamp}"
    dst_bucket = f"hsoj-bkp-test-dst-{stamp}"
    m_work = tmp / "minio"
    m_work.mkdir(parents=True, exist_ok=True)
    env_file = m_work / "backup.env"
    manifest_db = m_work / "minio-manifest.db"

    # Start with single target /minio-target-a
    env_file.write_text(
        f"ALIST_URL={base_url}\n"
        f"ALIST_TOKEN=static-test-token\n"
        f"ALIST_BASE_PATHS=/minio-target-a\n"
        f"MINIO_CONFIG_YAML=/home/cyril/HsOJ/api/config.yaml\n",
        encoding="utf-8",
    )

    s3.create_bucket(Bucket=src_bucket)
    s3.create_bucket(Bucket=dst_bucket)
    try:
        s3.put_object(Bucket=src_bucket, Key="uuid-keep-1", Body=b"alpha-content-123", ContentType="text/plain")
        s3.put_object(Bucket=src_bucket, Key="uuid-del-2", Body=b"to-be-deleted", ContentType="application/octet-stream")

        backup_cmd = [
            sys.executable, str(SCRIPT_DIR / "hsoj-minio-backup.py"),
            "--env-file", str(env_file),
            "--bucket", src_bucket,
            "--manifest-db", str(manifest_db),
            "--max-pack-mb", "1",
            "--lock-file", str(m_work / "minio.lock"),
        ]

        # Run 1 on target-a only
        subprocess.run(backup_cmd, check=True)

        # Now add second target /minio-target-b -> must backfill historical pack to target-b ONLY, without re-uploading to target-a!
        env_file.write_text(
            f"ALIST_URL={base_url}\n"
            f"ALIST_TOKEN=static-test-token\n"
            f"ALIST_BASE_PATHS=/minio-target-a,/minio-target-b\n"
            f"MINIO_CONFIG_YAML=/home/cyril/HsOJ/api/config.yaml\n",
            encoding="utf-8",
        )
        time.sleep(1.1)
        puts_before = len(state.put_log)
        subprocess.run(backup_cmd, check=True)
        bf_puts = state.put_log[puts_before:]
        assert not any(p.startswith("/minio-target-a/") for p in bf_puts), f"Unexpected redundant upload to target-a: {bf_puts}"
        assert any(p.startswith("/minio-target-b/minio/packs/") for p in bf_puts), f"Expected backfill pack to target-b: {bf_puts}"
        assert any(p == "/minio-target-b/minio/index.json" for p in bf_puts)

        # Run 3: idle across both targets -> 0 uploads
        puts_before = len(state.put_log)
        res_idle = subprocess.run(backup_cmd, check=True, capture_output=True, text=True)
        assert len(state.put_log) == puts_before, f"Expected zero uploads when both targets are synced: {state.put_log[puts_before:]}"
        assert "skipping upload" in res_idle.stdout or "skipping upload" in res_idle.stderr

        # Run 4: delete 1, add 1 -> syncs delta to BOTH targets
        s3.delete_object(Bucket=src_bucket, Key="uuid-del-2")
        s3.put_object(Bucket=src_bucket, Key="uuid-add-3", Body=b"{\"ok\":true}", ContentType="application/json")
        time.sleep(1.1)
        puts_before = len(state.put_log)
        subprocess.run(backup_cmd, check=True)
        delta_puts = state.put_log[puts_before:]
        assert any(p.startswith("/minio-target-a/minio/packs/") for p in delta_puts)
        assert any(p.startswith("/minio-target-b/minio/packs/") for p in delta_puts)

        # Simulate primary MinIO backup outage by removing /minio-target-a
        shutil.rmtree(state.fs_path("/minio-target-a"))

        # Restore into dst_bucket -> must fail over automatically to /minio-target-b!
        subprocess.run(
            [
                sys.executable, str(SCRIPT_DIR / "hsoj-minio-restore.py"),
                "--env-file", str(env_file),
                "--target-bucket", dst_bucket,
                "--yes",
            ],
            check=True,
        )

        restored_objs = {
            obj["Key"]: obj for obj in (s3.list_objects_v2(Bucket=dst_bucket).get("Contents") or [])
        }
        assert set(restored_objs.keys()) == {"uuid-keep-1", "uuid-add-3"}, f"Unexpected keys: {list(restored_objs.keys())}"
        obj1 = s3.get_object(Bucket=dst_bucket, Key="uuid-keep-1")
        assert obj1["Body"].read() == b"alpha-content-123"
        assert obj1["ContentType"] == "text/plain"
        obj3 = s3.get_object(Bucket=dst_bucket, Key="uuid-add-3")
        assert obj3["Body"].read() == b"{\"ok\":true}"
        assert obj3["ContentType"] == "application/json"
        print("  OK MinIO multi-target backfill + delta + failover restore verified")
    finally:
        for b in (src_bucket, dst_bucket):
            try:
                resp = s3.list_objects_v2(Bucket=b)
                for item in resp.get("Contents") or []:
                    s3.delete_object(Bucket=b, Key=item["Key"])
                s3.delete_bucket(Bucket=b)
            except Exception:  # noqa: BLE001
                pass


def main() -> int:
    with tempfile.TemporaryDirectory(prefix="hsoj-backup-e2e-") as tmpdir:
        tmp = Path(tmpdir)
        srv, state, base_url = start_mock_alist(tmp / "alist-data")
        try:
            test_alist_client(base_url, tmp)
            test_postgres_multi_target_lifecycle(base_url, state, tmp)
            test_minio_multi_target_lifecycle(base_url, state, tmp)
        finally:
            srv.shutdown()
    print("PASS All HsOJ multi-target Alist PostgreSQL & MinIO backup/restore tests passed.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
