#!/usr/bin/env python3
"""End-to-end verification suite with mock Alist server, ephemeral PG18 cluster, and MinIO temp buckets."""

from __future__ import annotations

import hashlib
import http.server
import json
import os
import posixpath
import runpy
import shutil
import socket
import sqlite3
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


def install_fixture_service_shims(bin_dir: Path, pg_data: Path, pg_sock: Path, pg_port: int, pg_user: str, marker: Path) -> None:
    """Install narrowly scoped systemctl/sudo stand-ins for the restore lifecycle test."""
    bin_dir.mkdir(parents=True, exist_ok=True)
    shim = bin_dir / "service-shim.py"
    shim.write_text(
        "#!/usr/bin/env python3\n"
        "import os, subprocess, sys\n"
        "from pathlib import Path\n"
        f"pg_data = {str(pg_data)!r}; pg_sock = {str(pg_sock)!r}; pg_port = {pg_port}; pg_user = {pg_user!r}; marker = {str(marker)!r}\n"
        "argv = sys.argv[1:]; name = Path(sys.argv[0]).name\n"
        "def _fixture_exception(exc_type, exc, tb):\n"
        "  Path(marker + '.error').write_text(str(exc))\n"
        "  sys.__excepthook__(exc_type, exc, tb)\n"
        "sys.excepthook = _fixture_exception\n"
        "if name == 'sudo':\n"
        "  while argv and argv[0] in ('-n',): argv.pop(0)\n"
        "  if len(argv) < 3 or argv[0] != '-u' or argv[1] != pg_user: sys.exit('fixture sudo rejected user/command')\n"
        "  argv = argv[2:]\n"
        "  if argv and argv[0] == 'env':\n"
        "    argv.pop(0)\n"
        "    while argv and '=' in argv[0] and not argv[0].startswith('/'): argv.pop(0)\n"
        "  if not argv: sys.exit('fixture sudo rejected empty command')\n"
        "  if argv[0] == 'systemctl' and len(argv) == 4 and argv[1] == '--user' and argv[3] == os.environ['FIXTURE_API_UNIT']: os.execvp(argv[0], argv)\n"
        "  if (argv[0] == '/usr/lib/postgresql/18/bin/psql' and '-h' in argv and argv[argv.index('-h') + 1] == pg_sock\n"
        "      and '-p' in argv and argv[argv.index('-p') + 1] == str(pg_port)): os.execvp(argv[0], argv)\n"
        "  sys.exit('fixture sudo rejected command: ' + repr(argv))\n"
        "if name != 'systemctl': sys.exit('unexpected shim invocation')\n"
        "user_mode = bool(argv and argv[0] == '--user')\n"
        "if user_mode: argv = argv[1:]\n"
        "if len(argv) != 2 or argv[1] not in (os.environ['FIXTURE_PG_UNIT'], os.environ['FIXTURE_API_UNIT']): sys.exit('fixture shim rejected unit: ' + repr(argv))\n"
        "action, unit = argv\n"
        "if unit == os.environ['FIXTURE_PG_UNIT']:\n"
        "  ctl = ['/usr/lib/postgresql/18/bin/pg_ctl', '-D', pg_data]\n"
        "  if action == 'stop':\n"
        "    status = subprocess.run(ctl + ['status'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)\n"
        "    sys.exit(subprocess.run(ctl + ['stop', '-m', 'fast'], check=False).returncode if status.returncode == 0 else 0)\n"
        "  if action != 'start': sys.exit('unsupported PG action: ' + action)\n"
        "  with open(Path(pg_data) / 'postgresql.auto.conf', 'a') as f: f.write(f\"\\nport = {pg_port}\\nunix_socket_directories = '{pg_sock}'\\nlisten_addresses = ''\\narchive_mode = off\\nlogging_collector = off\\n\")\n"
        "  sys.exit(subprocess.run(ctl + ['-l', str(Path(pg_data).parent / 'restored.log'), 'start'], check=False).returncode)\n"
        "if not user_mode or action != 'start': sys.exit(0)\n"
        "psql = ['/usr/lib/postgresql/18/bin/psql', '-h', pg_sock, '-p', str(pg_port), '-U', pg_user, '-d', 'hsoj', '-At', '-c']\n"
        "recovery = subprocess.check_output(psql + ['SELECT pg_is_in_recovery();'], text=True).strip()\n"
        "rows = subprocess.check_output(psql + ['SELECT name FROM items ORDER BY id;'], text=True).strip().splitlines()\n"
        "conf = (Path(pg_data) / 'postgresql.auto.conf').read_text()\n"
        "assert recovery in ('f', 'false'), recovery\n"
        "assert rows == ['initial', 'base-upload-race', 'multi-target-wal'], rows\n"
        "assert not any(line.strip().startswith(k + ' =') for line in conf.splitlines() for k in ('restore_command','recovery_target_time','recovery_target_timeline','recovery_target_action')), conf\n"
        "Path(marker).write_text('api-started-after-promotion-and-reset')\n",
        encoding="utf-8",
    )
    shim.chmod(0o755)
    for name in ("systemctl", "sudo"):
        (bin_dir / name).symlink_to(shim)


class MockAlistState:
    def __init__(self, root_dir: Path) -> None:
        self.root_dir = root_dir
        self.root_dir.mkdir(parents=True, exist_ok=True)
        self.valid_tokens = {"static-test-token"}
        self.put_log: list[str] = []
        self.on_put = None
        self.put_failures: dict[str, int] = {}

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
        normalized_path = normalize_remote_path(file_path)
        remaining_failures = self.state.put_failures.get(normalized_path, 0)
        if remaining_failures:
            self.state.put_failures[normalized_path] = remaining_failures - 1
            self._send_json({"code": 500, "message": "fixture injected PUT failure"}, status=500)
            return
        dst = self.state.fs_path(file_path)
        dst.parent.mkdir(parents=True, exist_ok=True)
        dst.write_bytes(data)
        self.state.put_log.append(normalize_remote_path(file_path))
        if self.state.on_put is not None:
            self.state.on_put(normalize_remote_path(file_path))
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


def test_minio_manifest_guards(tmp: Path) -> None:
    backup = runpy.run_path(str(SCRIPT_DIR / "hsoj-minio-backup.py"))
    configured_manifest = tmp / "configured-manifest.db"
    actual_manifest = tmp / "main-manifest.db"
    actual_manifest.touch()
    configured_manifest.symlink_to(actual_manifest)
    guard = backup["manifest_selection_error"]
    assert guard(actual_manifest, configured_manifest, "artifact-bucket", "main-bucket", "minio/artifacts")
    assert guard(configured_manifest, configured_manifest, "main-bucket", "main-bucket", "minio") is None

    legacy_path = tmp / "legacy-manifest.db"
    conn = sqlite3.connect(legacy_path)
    init_db = backup["init_db"]
    init_db(conn, "/backup-target", "main-bucket", "minio")
    conn.execute(
        "INSERT INTO packs (pack_id, run_id, remote_path, object_count, raw_bytes, compressed_bytes, sha256, created_at) "
        "VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
        ("p1", "r1", "/backup-target/minio/packs/p1.tar.zst", 1, 1, 1, "abc", "2026-01-01T00:00:00Z"),
    )
    conn.execute("DROP TABLE backup_identity")
    conn.commit()
    try:
        init_db(conn, "/backup-target", "main-bucket", "minio/artifacts")
    except RuntimeError as exc:
        assert "no bucket/namespace identity" in str(exc)
    else:
        raise AssertionError("Custom namespace adopted rows from a legacy manifest")
    init_db(conn, "/backup-target", "main-bucket", "minio")
    assert conn.execute("SELECT bucket, namespace FROM backup_identity").fetchone() == ("main-bucket", "minio")
    conn.close()
    print("  OK MinIO manifest path and legacy identity guards")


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

        # Archive a segment while the base tar is being uploaded. The upload
        # callback runs after the HTTP body lands, before the client gets ACK.
        raced_segments: list[str] = []
        raced = False

        def archive_wal_during_base_upload(remote_path: str) -> None:
            nonlocal raced
            if raced or not remote_path.endswith("/base.tar.zst"):
                return
            raced = True
            psql_prefix = [f"{PG_BIN}/psql", "-X", "-v", "ON_ERROR_STOP=1", "-h", str(src_sock),
                           "-p", str(src_port), "-U", user, "-d", "hsoj"]
            subprocess.run(psql_prefix + ["-c", "INSERT INTO items(name) VALUES ('base-upload-race');"],
                           check=True, stdout=subprocess.DEVNULL)
            switch = subprocess.run(psql_prefix + ["-At", "-c", "SELECT pg_walfile_name(pg_switch_wal());"],
                                    check=True, capture_output=True, text=True)
            switched_segment = switch.stdout.strip()
            deadline = time.monotonic() + 20
            while time.monotonic() < deadline:
                if (wal_spool / switched_segment).is_file():
                    raced_segments[:] = [switched_segment]
                    return
                time.sleep(0.1)
            raise AssertionError("WAL segment was not archived during base upload")

        state.on_put = archive_wal_during_base_upload
        # Run 1: aligned basebackup uploaded to BOTH targets
        puts_before = len(state.put_log)
        subprocess.run(common_pg_args, check=True)
        state.on_put = None
        run1_puts = state.put_log[puts_before:]
        assert any(p.startswith("/pg-target-a/postgres/") and p.endswith("/base.tar.zst") for p in run1_puts)
        assert any(p.startswith("/pg-target-b/postgres/") and p.endswith("/base.tar.zst") for p in run1_puts)

        restore = runpy.run_path(str(SCRIPT_DIR / "hsoj-pg-restore.py"))
        for name in ("a", "b"):
            index = json.loads(state.fs_path(f"/pg-target-{name}/postgres/index.json").read_text(encoding="utf-8"))
            base = index["generations"][-1]
            assert restore["parse_iso_utc"](base["completed_at"]) > restore["parse_iso_utc"](base["created_at"])
            try:
                restore["select_generation_and_wals"](index, generation_id="", target=base["created_at"])
            except RuntimeError as exc:
                assert "verified completion" in str(exc)
            else:
                raise AssertionError("PITR accepted an unfinished base")

        assert raced_segments, "base upload callback did not archive a WAL segment"
        assert all((wal_spool / name).exists() for name in raced_segments), "base backup must not acknowledge WAL"

        # The next ordinary invocation (without --force-wal) must see and
        # publish the segment that arrived during the base upload. Fail one
        # mirror's index acknowledgement and prove durable local retry state.
        state.put_failures["/pg-target-b/postgres/index.json"] = 3
        puts_before = len(state.put_log)
        failed_flush = subprocess.run(common_pg_args, capture_output=True, text=True)
        assert failed_flush.returncode != 0, "injected mirror index failure unexpectedly succeeded"
        run2_puts = state.put_log[puts_before:]
        assert any(p.startswith("/pg-target-a/postgres/") and "/wal/wal_" in p for p in run2_puts), run2_puts
        assert any(p.startswith("/pg-target-b/postgres/") and "/wal/wal_" in p for p in run2_puts), run2_puts
        assert all((wal_spool / name).exists() for name in raced_segments), "partial mirror ACK must retain raw WAL"
        assert list(wal_pending.glob("wal_*.meta.json")), "partial mirror ACK must retain durable pending manifest"
        subprocess.run(common_pg_args, check=True)
        for target in ("/pg-target-a", "/pg-target-b"):
            index = json.loads(state.fs_path(target + "/postgres/index.json").read_text(encoding="utf-8"))
            all_segments = {seg for gen in index["generations"] for wal in gen.get("wals", []) for seg in wal.get("segments", [])}
            assert set(raced_segments).issubset(all_segments), f"{target} index did not acknowledge raced WAL"
        assert not any((wal_spool / name).exists() for name in raced_segments), "acknowledged WAL should be removed from spool"

        # Run 3: idle -> 0 uploads
        puts_before = len(state.put_log)
        res_skip = subprocess.run(common_pg_args, check=True, capture_output=True, text=True)
        assert len(state.put_log) == puts_before, f"Expected zero uploads on idle DB, got {state.put_log[puts_before:]}"
        assert "skipping upload" in res_skip.stdout or "skipping upload" in res_skip.stderr

        # Run 4: insert row -> WAL uploaded to BOTH targets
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

        # Make lexicographically later target B stale, while tying its latest
        # indexed WAL timestamp with fresh target A. Latest must favor the
        # source with the fuller recovery point, not the path-name tie-break.
        index_b_path = state.fs_path("/pg-target-b/postgres/index.json")
        original_index_b = index_b_path.read_bytes()
        stale_index = json.loads(original_index_b)
        stale_gen = stale_index["generations"][-1]
        fresh_index = json.loads(state.fs_path("/pg-target-a/postgres/index.json").read_text(encoding="utf-8"))
        fresh_gen = fresh_index["generations"][-1]
        assert len(stale_gen.get("wals", [])) >= 2 and len(fresh_gen.get("wals", [])) >= 2
        stale_gen["wals"] = stale_gen["wals"][:-1]
        tied_timestamp = fresh_gen["wals"][-2]["created_at"]
        fresh_gen["wals"][-1]["created_at"] = tied_timestamp
        stale_gen["wals"][-1]["created_at"] = tied_timestamp
        state.fs_path("/pg-target-a/postgres/index.json").write_text(json.dumps(fresh_index), encoding="utf-8")
        index_b_path.write_text(json.dumps(stale_index), encoding="utf-8")
        env_file.write_text(env_file.read_text(encoding="utf-8").replace(
            "ALIST_BASE_PATHS=/pg-target-a,/pg-target-b", "ALIST_BASE_PATHS=/pg-target-b,/pg-target-a"
        ), encoding="utf-8")
        latest_plan = subprocess.run(
            [sys.executable, str(SCRIPT_DIR / "hsoj-pg-restore.py"), "--env-file", str(env_file),
             "--mode", "rebuild", "--target", "latest", "--data-dir", str(dst_data),
             "--restore-wal-dir", str(restore_wal), "--dry-run"],
            check=True, capture_output=True, text=True,
        )
        assert "primary_target=/pg-target-a" in latest_plan.stdout + latest_plan.stderr
        index_b_path.write_bytes(original_index_b)
        env_file.write_text(env_file.read_text(encoding="utf-8").replace(
            "ALIST_BASE_PATHS=/pg-target-b,/pg-target-a", "ALIST_BASE_PATHS=/pg-target-a,/pg-target-b"
        ), encoding="utf-8")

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
            assert rows == ["initial", "base-upload-race", "multi-target-wal"], f"Unexpected restored rows: {rows}"
            print(f"  OK PostgreSQL multi-target failover restore verified exact rows: {rows}")
        finally:
            subprocess.run([f"{PG_BIN}/pg_ctl", "-D", str(dst_data), "stop", "-m", "immediate"], check=False)

        # Exercise the production service-control branch with fixture-only
        # units and a PATH shim. The shim starts the real temporary PG cluster
        # and verifies API start occurs only after promotion and ALTER RESET.
        shutil.rmtree(dst_data, ignore_errors=True)
        shutil.rmtree(restore_wal, ignore_errors=True)
        service_pg_sock = pg_work / "service_sock"
        service_pg_sock.mkdir(parents=True, exist_ok=True)
        os.chmod(service_pg_sock, 0o700)
        service_pg_port = free_port()
        api_started = pg_work / "api-started.marker"
        shim_dir = pg_work / "service-bin"
        install_fixture_service_shims(shim_dir, dst_data, service_pg_sock, service_pg_port, user, api_started)
        env_file.write_text(
            f"ALIST_URL={base_url}\nALIST_TOKEN=static-test-token\nALIST_BASE_PATHS=/pg-target-a,/pg-target-b\n"
            f"PG_DB=hsoj\nPG_HOST={service_pg_sock}\nPG_PORT={service_pg_port}\nPG_USER={user}\n",
            encoding="utf-8",
        )
        fixture_pg_unit = f"hsoj-test-pg-{os.getpid()}.service"
        fixture_api_unit = f"hsoj-test-api-{os.getpid()}.service"
        service_env = os.environ.copy()
        service_env["PATH"] = f"{shim_dir}:{service_env.get('PATH', '')}"
        service_env["FIXTURE_PG_UNIT"] = fixture_pg_unit
        service_env["FIXTURE_API_UNIT"] = fixture_api_unit
        try:
            service_restore = subprocess.run(
                [sys.executable, str(SCRIPT_DIR / "hsoj-pg-restore.py"), "--env-file", str(env_file),
                 "--mode", "rebuild", "--target", "latest", "--data-dir", str(dst_data),
                 "--restore-wal-dir", str(restore_wal), "--pg-service", fixture_pg_unit,
                 "--api-service", fixture_api_unit, "--api-user", user, "--pg-owner", user, "--yes"],
                check=False, capture_output=True, text=True, env=service_env,
            )
            err_file = Path(str(api_started) + ".error")
            assert service_restore.returncode == 0, service_restore.stdout + service_restore.stderr + (err_file.read_text() if err_file.exists() else "")
            assert api_started.read_text(encoding="utf-8") == "api-started-after-promotion-and-reset"
            print("  OK service-control restore promoted PostgreSQL, reset recovery settings, then resumed API")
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
    artifact_dst_bucket = f"hsoj-bkp-test-artifact-{stamp}"
    artifact_src_bucket = f"hsoj-bkp-test-artifact-src-{stamp}"
    m_work = tmp / "minio"
    m_work.mkdir(parents=True, exist_ok=True)
    env_file = m_work / "backup.env"
    manifest_db = m_work / "minio-manifest.db"
    artifact_manifest_db = m_work / "artifact-manifest.db"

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
    s3.create_bucket(Bucket=artifact_dst_bucket)
    s3.create_bucket(Bucket=artifact_src_bucket)
    try:
        s3.put_object(Bucket=src_bucket, Key="uuid-keep-1", Body=b"alpha-content-123", ContentType="text/plain")
        s3.put_object(Bucket=src_bucket, Key="uuid-del-2", Body=b"to-be-deleted", ContentType="application/octet-stream")

        backup_cmd = [
            sys.executable, str(SCRIPT_DIR / "hsoj-minio-backup.py"),
            "--env-file", str(env_file),
            "--bucket", src_bucket,
            "--namespace", "minio/test-main",
            "--manifest-db", str(manifest_db),
            "--max-pack-mb", "1",
            "--lock-file", str(m_work / "minio.lock"),
        ]

        # Run 1 on target-a only
        no_namespace_override = backup_cmd[:backup_cmd.index("--namespace")]
        no_namespace_override += backup_cmd[backup_cmd.index("--namespace") + 2:]
        rejected = subprocess.run(no_namespace_override, capture_output=True, text=True)
        assert rejected.returncode == 2 and "requires a distinct --namespace" in rejected.stderr
        subprocess.run(backup_cmd, check=True)
        mismatch = subprocess.run(
            backup_cmd[:backup_cmd.index("--bucket") + 1] + [artifact_src_bucket]
            + backup_cmd[backup_cmd.index("--bucket") + 2:],
            capture_output=True,
            text=True,
        )
        assert mismatch.returncode != 0 and "Manifest is bound to bucket/namespace" in mismatch.stderr, mismatch.stderr
        wrong_namespace = backup_cmd.copy()
        wrong_namespace[wrong_namespace.index("--namespace") + 1] = "minio/other"
        namespace_mismatch = subprocess.run(wrong_namespace, capture_output=True, text=True)
        assert namespace_mismatch.returncode != 0 and "Manifest is bound to bucket/namespace" in namespace_mismatch.stderr, namespace_mismatch.stderr
        bad_namespace = backup_cmd.copy()
        bad_namespace[bad_namespace.index("--namespace") + 1] = "minio/../minio"
        invalid_namespace = subprocess.run(bad_namespace, capture_output=True, text=True)
        assert invalid_namespace.returncode == 2 and "cannot contain" in invalid_namespace.stderr, invalid_namespace.stderr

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
        assert any(p.startswith("/minio-target-b/minio/test-main/packs/") for p in bf_puts), f"Expected backfill pack to target-b: {bf_puts}"
        assert any(p == "/minio-target-b/minio/test-main/index.json" for p in bf_puts)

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
        assert any(p.startswith("/minio-target-a/minio/test-main/packs/") for p in delta_puts)
        assert any(p.startswith("/minio-target-b/minio/test-main/packs/") for p in delta_puts)

        # Simulate primary MinIO backup outage by removing /minio-target-a
        shutil.rmtree(state.fs_path("/minio-target-a"))

        # Restore into dst_bucket -> must fail over automatically to /minio-target-b!
        subprocess.run(
            [
                sys.executable, str(SCRIPT_DIR / "hsoj-minio-restore.py"),
                "--env-file", str(env_file),
                "--namespace", "minio/test-main",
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

        # Artifact runs get an independent namespace and manifest, preserving worker user metadata.
        s3.put_object(
            Bucket=artifact_src_bucket,
            Key="8ca8050f-331e-4a10-948e-41f9b2aacb22",
            Body=b"terminal-result-bytes",
            ContentType="application/octet-stream",
            Metadata={"hsoj-job-id": "job-1", "hsoj-run-id": "run-1", "hsoj-attempt": "2", "hsoj-kind": "output", "hsoj-sha256": hashlib.sha256(b"terminal-result-bytes").hexdigest()},
        )
        artifact_namespace = "minio/hsoj-judge-artifacts"
        env_file.write_text(
            f"ALIST_URL={base_url}\n"
            f"ALIST_TOKEN=static-test-token\n"
            f"ALIST_BASE_PATHS=/minio-target-b\n"
            f"MINIO_CONFIG_YAML=/home/cyril/HsOJ/api/config.yaml\n",
            encoding="utf-8",
        )
        artifact_backup_cmd = [
            sys.executable, str(SCRIPT_DIR / "hsoj-minio-backup.py"),
            "--env-file", str(env_file),
            "--bucket", artifact_src_bucket,
            "--namespace", artifact_namespace,
            "--manifest-db", str(artifact_manifest_db),
            "--max-pack-mb", "1",
            "--lock-file", str(m_work / "artifact.lock"),
        ]
        subprocess.run(artifact_backup_cmd, check=True)
        artifact_index = state.fs_path(f"/minio-target-b/{artifact_namespace}/index.json")
        artifact_index_data = json.loads(artifact_index.read_text())
        assert artifact_index_data["bucket"] == artifact_src_bucket
        versioned_manifest = artifact_index_data["manifest_db"]["versioned_remote_path"]
        assert versioned_manifest == f"/minio-target-b/{artifact_namespace}/manifests/manifest_{artifact_index_data['latest_run_id']}.db.zst"
        assert state.fs_path(versioned_manifest).is_file(), f"Versioned artifact manifest missing: {versioned_manifest}"
        subprocess.run(
            [
                sys.executable, str(SCRIPT_DIR / "hsoj-minio-restore.py"),
                "--env-file", str(env_file),
                "--namespace", artifact_namespace,
                "--target-bucket", artifact_dst_bucket,
                "--yes",
            ],
            check=True,
        )
        restored_artifact = s3.get_object(Bucket=artifact_dst_bucket, Key="8ca8050f-331e-4a10-948e-41f9b2aacb22")
        assert restored_artifact["Body"].read() == b"terminal-result-bytes"
        assert restored_artifact["Metadata"]["hsoj-job-id"] == "job-1"
        assert restored_artifact["Metadata"]["hsoj-sha256"] == hashlib.sha256(b"terminal-result-bytes").hexdigest()
        print("  OK MinIO multi-target backfill + delta + failover restore verified")
    finally:
        for b in (src_bucket, dst_bucket, artifact_dst_bucket, artifact_src_bucket):
            try:
                resp = s3.list_objects_v2(Bucket=b)
                for item in resp.get("Contents") or []:
                    s3.delete_object(Bucket=b, Key=item["Key"])
                s3.delete_bucket(Bucket=b)
            except Exception:  # noqa: BLE001
                pass


def main() -> int:
    postgres_only = "--postgres-only" in sys.argv[1:]
    with tempfile.TemporaryDirectory(prefix="hsoj-backup-e2e-") as tmpdir:
        tmp = Path(tmpdir)
        srv, state, base_url = start_mock_alist(tmp / "alist-data")
        try:
            test_minio_manifest_guards(tmp)
            if not postgres_only:
                test_alist_client(base_url, tmp)
            test_postgres_multi_target_lifecycle(base_url, state, tmp)
            if not postgres_only:
                test_minio_multi_target_lifecycle(base_url, state, tmp)
        finally:
            srv.shutdown()
    print("PASS PostgreSQL backup/restore tests passed." if postgres_only else "PASS All HsOJ multi-target Alist PostgreSQL & MinIO backup/restore tests passed.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
