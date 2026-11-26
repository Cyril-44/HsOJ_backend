#!/usr/bin/env python3
"""PostgreSQL 18 rollback / bare-metal rebuild tool from multi-target Alist backups."""

from __future__ import annotations

import argparse
import datetime as dt
import os
import pwd
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from alist_client import AlistClient  # noqa: E402
from common import (  # noqa: E402
    DEFAULT_ENV_FILE,
    env_get,
    load_env_file,
    setup_logging,
    utc_stamp,
)

LOG = setup_logging("hsoj-pg-restore")

DEFAULT_DATA_DIR = "/var/lib/postgresql/18/main"
DEFAULT_RESTORE_WAL_DIR = "/var/backups/hsoj/pg-restore-wal"


def parse_iso_utc(raw: str) -> dt.datetime:
    normalized = raw.strip()
    if normalized.endswith("Z"):
        normalized = normalized[:-1] + "+00:00"
    parsed = dt.datetime.fromisoformat(normalized)
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=dt.timezone.utc)
    return parsed.astimezone(dt.timezone.utc)


def select_generation_and_wals(
    index: Dict[str, Any],
    *,
    generation_id: str,
    target: str,
) -> tuple[Dict[str, Any], List[Dict[str, Any]], Optional[str]]:
    generations: List[Dict[str, Any]] = index.get("generations") or []
    if not generations:
        raise RuntimeError("No PostgreSQL generations found in Alist index.json")

    selected_gen: Optional[Dict[str, Any]] = None
    target_time_sql: Optional[str] = None

    if generation_id:
        for gen in generations:
            if gen.get("id") == generation_id:
                selected_gen = gen
                break
        if selected_gen is None:
            raise RuntimeError(f"Generation {generation_id} not found in index.json")
    elif target and target != "latest":
        for gen in generations:
            for w in gen.get("wals") or []:
                if w.get("id") == target or w.get("bundle_name") == target:
                    selected_gen = gen
                    break
            if selected_gen is not None:
                break
        if selected_gen is None:
            target_dt = parse_iso_utc(target)
            target_time_sql = target_dt.strftime("%Y-%m-%d %H:%M:%S+00")
            candidates = [
                g for g in generations if parse_iso_utc(g["created_at"]) <= target_dt
            ]
            if not candidates:
                raise RuntimeError(f"No base generation created at or before {target}")
            selected_gen = candidates[-1]
    else:
        selected_gen = generations[-1]

    all_wals: List[Dict[str, Any]] = list(selected_gen.get("wals") or [])
    if target in ("", "latest"):
        return selected_gen, all_wals, None

    if target_time_sql is not None:
        target_dt = parse_iso_utc(target)
        needed: List[Dict[str, Any]] = []
        for w in all_wals:
            needed.append(w)
            if parse_iso_utc(w["created_at"]) >= target_dt:
                break
        return selected_gen, needed, target_time_sql

    needed = []
    found = False
    for w in all_wals:
        needed.append(w)
        if w.get("id") == target or w.get("bundle_name") == target:
            found = True
            break
    if not found:
        raise RuntimeError(f"Target WAL bundle {target} not found in generation {selected_gen['id']}")
    return selected_gen, needed, None


def extract_tar_zst(archive_path: Path, dst_dir: Path) -> None:
    dst_dir.mkdir(parents=True, exist_ok=True)
    zstd_proc = subprocess.Popen(
        ["zstd", "-dc", str(archive_path)],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    tar_proc = subprocess.Popen(
        ["tar", "-xf", "-", "-C", str(dst_dir)],
        stdin=zstd_proc.stdout,
        stderr=subprocess.PIPE,
    )
    assert zstd_proc.stdout is not None
    zstd_proc.stdout.close()
    _, tar_err = tar_proc.communicate()
    _, zstd_err = zstd_proc.communicate()
    if zstd_proc.returncode != 0:
        raise RuntimeError(f"zstd decompress failed for {archive_path}: {zstd_err.decode(errors='replace')}")
    if tar_proc.returncode != 0:
        raise RuntimeError(f"tar extract failed for {archive_path}: {tar_err.decode(errors='replace')}")


def run_user_systemctl(user_name: str, args: List[str], check: bool = True) -> subprocess.CompletedProcess[str]:
    uid = pwd.getpwnam(user_name).pw_uid
    env = {"XDG_RUNTIME_DIR": f"/run/user/{uid}"}
    cmd = ["systemctl", "--user", *args]
    if os.geteuid() == 0:
        cmd = ["sudo", "-n", "-u", user_name, "env", f"XDG_RUNTIME_DIR=/run/user/{uid}", "systemctl", "--user", *args]
        return subprocess.run(cmd, capture_output=True, text=True, check=check)
    merged = os.environ.copy()
    merged.update(env)
    return subprocess.run(cmd, env=merged, capture_output=True, text=True, check=check)


def configure_recovery(
    data_dir: Path,
    restore_wal_dir: Path,
    target_time_sql: Optional[str],
) -> None:
    (data_dir / "standby.signal").unlink(missing_ok=True)
    (data_dir / "recovery.signal").write_text("", encoding="utf-8")
    auto_conf = data_dir / "postgresql.auto.conf"
    existing_lines: List[str] = []
    if auto_conf.is_file():
        skip_keys = (
            "restore_command",
            "recovery_target_time",
            "recovery_target_timeline",
            "recovery_target_action",
        )
        for line in auto_conf.read_text(encoding="utf-8").splitlines():
            stripped = line.strip()
            if any(stripped.startswith(k) for k in skip_keys):
                continue
            existing_lines.append(line)

    existing_lines.append(f"restore_command = 'cp {restore_wal_dir}/%f %p'")
    existing_lines.append("recovery_target_timeline = 'latest'")
    existing_lines.append("recovery_target_action = 'promote'")
    if target_time_sql:
        existing_lines.append(f"recovery_target_time = '{target_time_sql}'")

    auto_conf.write_text("\n".join(existing_lines) + "\n", encoding="utf-8")


def list_points(target_path: str, index: Dict[str, Any]) -> None:
    gens = index.get("generations") or []
    print(f"=== Target: {target_path} | Database: {index.get('database', 'hsoj')} | Generations: {len(gens)} ===")
    for gen in gens:
        wals = gen.get("wals") or []
        print(
            f"  Generation {gen['id']}  created={gen['created_at']}  "
            f"timeline={gen.get('timeline_id')}  base_size={gen.get('base_size')} bytes  "
            f"lsn={gen.get('start_wal_lsn')}..{gen.get('end_wal_lsn')}"
        )
        if not wals:
            print("    (no WAL bundles)")
            continue
        for w in wals:
            segs = w.get("segments") or []
            print(
                f"    - id={w['id']}  created={w['created_at']}  "
                f"segments={len(segs)} ({segs[0]}..{segs[-1]})  size={w.get('size')} bytes"
            )


def load_available_targets(clients: List[AlistClient]) -> List[Tuple[AlistClient, Dict[str, Any]]]:
    available: List[Tuple[AlistClient, Dict[str, Any]]] = []
    for client in clients:
        try:
            idx = client.download_json(client.remote("postgres", "index.json"), default=None)
            if idx and isinstance(idx, dict) and idx.get("generations"):
                available.append((client, idx))
            else:
                LOG.warning("[%s] No valid postgres/index.json generations present.", client.base_path)
        except Exception as exc:  # noqa: BLE001
            LOG.warning("[%s] Failed querying postgres/index.json: %s", client.base_path, exc)
    return available


def download_with_failover(
    candidates: List[Tuple[AlistClient, str, Optional[str]]],
    dst_path: Path,
    label: str,
) -> None:
    last_err: Optional[Exception] = None
    for client, remote_path, expected_sha in candidates:
        try:
            LOG.info("[%s] Downloading & verifying %s (%s)...", client.base_path, label, remote_path)
            client.download_file(remote_path, dst_path, expected_sha256=expected_sha)
            return
        except Exception as exc:  # noqa: BLE001
            last_err = exc
            LOG.warning("[%s] Download failed for %s (%s); trying next mirror if any...", client.base_path, label, exc)
    raise RuntimeError(f"Failed to download {label} from all Alist targets: {last_err}") from last_err


def parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description="HsOJ PostgreSQL rollback / rebuild tool from multi-target Alist")
    ap.add_argument("--env-file", default=DEFAULT_ENV_FILE)
    ap.add_argument("--alist-path", default="", help="Optional specific Alist base path to restore from")
    ap.add_argument("--list", action="store_true", help="List available backup generations and WAL recovery points")
    ap.add_argument("--mode", choices=["rollback", "rebuild"], default="rollback")
    ap.add_argument("--target", default="latest", help="'latest', WAL bundle id, or ISO/UTC timestamp 'YYYY-MM-DD HH:MM:SS+00'")
    ap.add_argument("--generation", default="", help="Specific generation id (optional)")
    ap.add_argument("--data-dir", default="")
    ap.add_argument("--restore-wal-dir", default="")
    ap.add_argument("--pg-service", default="postgresql@18-main.service")
    ap.add_argument("--api-service", default="hsoj-api.service")
    ap.add_argument("--api-user", default="cyril")
    ap.add_argument("--pg-owner", default="postgres")
    ap.add_argument("--no-service-control", action="store_true", help="Only populate --data-dir and recovery files without calling systemd")
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--yes", action="store_true", help="Confirm destructive live cluster replacement without interactive prompt")
    return ap.parse_args()


def main() -> int:
    args = parse_args()
    env = load_env_file(args.env_file)
    clients = AlistClient.from_env_all(env, override_path=args.alist_path)
    if not clients or not clients[0].is_configured():
        LOG.error("Alist is not configured in %s", args.env_file)
        return 1

    available = load_available_targets(clients)
    if not available:
        LOG.error("No valid PostgreSQL backup generations found across %d Alist target(s).", len(clients))
        return 1

    if args.list:
        for client, idx in available:
            list_points(client.base_path, idx)
        return 0

    data_dir = Path(args.data_dir or env_get(env, "PG_DATA_DIR", DEFAULT_DATA_DIR))
    restore_wal_dir = Path(args.restore_wal_dir or env_get(env, "PG_RESTORE_WAL_DIR", DEFAULT_RESTORE_WAL_DIR))
    pg_db = env_get(env, "PG_DB", "hsoj")

    # Select plan from first reachable target that satisfies --generation / --target
    selected_pair: Optional[Tuple[AlistClient, Dict[str, Any], Dict[str, Any], List[Dict[str, Any]], Optional[str]]] = None
    last_sel_err: Optional[Exception] = None
    for client, idx in available:
        try:
            gen, wals, target_time_sql = select_generation_and_wals(
                idx,
                generation_id=args.generation,
                target=args.target,
            )
            selected_pair = (client, idx, gen, wals, target_time_sql)
            break
        except Exception as exc:  # noqa: BLE001
            last_sel_err = exc
    if selected_pair is None:
        raise RuntimeError(f"Could not locate target recovery point across targets: {last_sel_err}")

    primary_client, _, gen, wals, target_time_sql = selected_pair

    LOG.info(
        "Plan: mode=%s primary_target=%s generation=%s wal_bundles=%d target=%s target_time=%s data_dir=%s",
        args.mode,
        primary_client.base_path,
        gen["id"],
        len(wals),
        args.target,
        target_time_sql or "(end of selected WALs)",
        data_dir,
    )
    if args.dry_run:
        return 0

    if not args.no_service_control and not args.yes:
        reply = input(f"Proceed with {args.mode} overwriting {data_dir}? Type YES to continue: ")
        if reply.strip() != "YES":
            LOG.info("Aborted by user.")
            return 1

    with tempfile.TemporaryDirectory(prefix="hsoj-pg-dl-") as tmpdir:
        tmp = Path(tmpdir)
        base_candidates: List[Tuple[AlistClient, str, Optional[str]]] = []
        for client, idx in available:
            alt_gen = next((g for g in idx.get("generations") or [] if g.get("id") == gen["id"]), None)
            if alt_gen and alt_gen.get("base_sha256") == gen.get("base_sha256"):
                base_candidates.append((client, alt_gen["base_file"], alt_gen.get("base_sha256")))
        if not base_candidates:
            base_candidates.append((primary_client, gen["base_file"], gen.get("base_sha256")))

        base_local = tmp / "base.tar.zst"
        download_with_failover(base_candidates, base_local, f"base generation {gen['id']}")

        wal_locals: List[Path] = []
        for idx_num, w in enumerate(wals, 1):
            w_local = tmp / f"wal_{idx_num:04d}_{w['bundle_name']}"
            wal_candidates: List[Tuple[AlistClient, str, Optional[str]]] = []
            for client, idx in available:
                alt_gen = next((g for g in idx.get("generations") or [] if g.get("id") == gen["id"]), None)
                if not alt_gen:
                    continue
                alt_wal = next((aw for aw in alt_gen.get("wals") or [] if aw.get("bundle_name") == w["bundle_name"]), None)
                if alt_wal and alt_wal.get("sha256") == w.get("sha256"):
                    wal_candidates.append((client, alt_wal["remote_path"], alt_wal.get("sha256")))
            if not wal_candidates:
                wal_candidates.append((primary_client, w["remote_path"], w.get("sha256")))
            download_with_failover(wal_candidates, w_local, f"WAL {idx_num}/{len(wals)} ({w['bundle_name']})")
            wal_locals.append(w_local)

        if not args.no_service_control:
            LOG.info("Stopping %s and %s...", args.api_service, args.pg_service)
            run_user_systemctl(args.api_user, ["stop", args.api_service], check=False)
            subprocess.run(["systemctl", "stop", args.pg_service], check=True)

        if data_dir.exists() and any(data_dir.iterdir()):
            if args.mode == "rebuild" and args.no_service_control:
                raise RuntimeError(f"Rebuild target directory is not empty: {data_dir}")
            backup_old = data_dir.with_name(f"{data_dir.name}.pre-restore.{utc_stamp()}")
            LOG.info("Preserving previous data directory at %s", backup_old)
            shutil.move(str(data_dir), str(backup_old))

        data_dir.mkdir(parents=True, exist_ok=True)
        os.chmod(data_dir, 0o700)

        if restore_wal_dir.exists():
            shutil.rmtree(restore_wal_dir)
        restore_wal_dir.mkdir(parents=True, exist_ok=True)

        LOG.info("Extracting base backup into %s...", data_dir)
        extract_tar_zst(base_local, data_dir)
        for w_local in wal_locals:
            extract_tar_zst(w_local, restore_wal_dir)

        configure_recovery(data_dir, restore_wal_dir, target_time_sql)

        if os.geteuid() == 0 and args.pg_owner:
            pw = pwd.getpwnam(args.pg_owner)
            for path_root in (data_dir, restore_wal_dir):
                for root_dir, dirs, files in os.walk(path_root):
                    os.chown(root_dir, pw.pw_uid, pw.pw_gid)
                    for name in files:
                        os.lchown(os.path.join(root_dir, name), pw.pw_uid, pw.pw_gid)
                os.chown(path_root, pw.pw_uid, pw.pw_gid)
            os.chmod(data_dir, 0o700)
            os.chmod(restore_wal_dir, 0o750)

        if args.no_service_control:
            LOG.info("Data directory %s populated and recovery configured (--no-service-control).", data_dir)
            return 0

        LOG.info("Starting %s for PITR replay...", args.pg_service)
        subprocess.run(["systemctl", "start", args.pg_service], check=True)

        deadline = time.monotonic() + 300.0
        while time.monotonic() < deadline:
            res = subprocess.run(
                ["sudo", "-n", "-u", args.pg_owner, "psql", "-d", "postgres", "-At", "-c", "SELECT pg_is_in_recovery();"],
                capture_output=True,
                text=True,
            )
            if res.returncode == 0 and res.stdout.strip() in ("f", "false"):
                break
            time.sleep(1.0)
        else:
            raise RuntimeError("PostgreSQL did not finish recovery and promote within 300s")

        reset_sql = """
        ALTER SYSTEM RESET restore_command;
        ALTER SYSTEM RESET recovery_target_time;
        ALTER SYSTEM RESET recovery_target_timeline;
        ALTER SYSTEM RESET recovery_target_action;
        SELECT pg_reload_conf();
        """
        subprocess.run(["sudo", "-n", "-u", args.pg_owner, "psql", "-d", "postgres", "-c", reset_sql], check=True)

        verify_sql = "SELECT count(*) FROM information_schema.tables WHERE table_schema NOT IN ('pg_catalog','information_schema');"
        tbl_count = subprocess.check_output(
            ["sudo", "-n", "-u", args.pg_owner, "psql", "-d", pg_db, "-At", "-c", verify_sql],
            text=True,
        ).strip()
        LOG.info("Database %s recovered cleanly (%s user tables visible).", pg_db, tbl_count)

        shutil.rmtree(restore_wal_dir, ignore_errors=True)
        LOG.info("Starting %s...", args.api_service)
        run_user_systemctl(args.api_user, ["start", args.api_service], check=True)
        LOG.info("Restore finished cleanly.")
        return 0


if __name__ == "__main__":
    raise SystemExit(main())
