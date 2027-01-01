#!/usr/bin/env python3
"""PostgreSQL 18 incremental backup (base + hourly WAL bundles) to multi-target Alist."""

from __future__ import annotations

import argparse
import datetime as dt
import json
import os
import re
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
    LockHeldError,
    acquire_flock,
    env_get,
    env_int,
    load_env_file,
    setup_logging,
    sha256_file,
    utc_now,
    utc_stamp,
)

LOG = setup_logging("hsoj-pg-backup")

DEFAULT_STATE_FILE = "/var/lib/hsoj-backup/pg-state.json"
DEFAULT_WAL_SPOOL = "/var/backups/hsoj/pg-wal-spool"
DEFAULT_WAL_PENDING = "/var/backups/hsoj/pg-wal-pending"
DEFAULT_LEGACY_DIR = "/var/backups/hsoj/legacy-dbs"
DEFAULT_LOCK_FILE = "/run/lock/hsoj-pg-backup.lock"
WAL_FILE_RE = re.compile(r"^(?:[0-9A-F]{24}|[0-9A-F]{8}\.history)$")


def build_pg_cmd(binary: str, args: List[str], *, pg_run_as: str) -> List[str]:
    cmd = [binary, *args]
    if pg_run_as and os.geteuid() == 0:
        return ["sudo", "-n", "-u", pg_run_as, *cmd]
    return cmd


def pg_conn_args(host: str, port: int, user: str) -> List[str]:
    args: List[str] = []
    if host:
        args.extend(["-h", host])
    if port:
        args.extend(["-p", str(port)])
    if user:
        args.extend(["-U", user])
    return args


def query_pg_scalar(
    sql: str,
    *,
    db: str,
    host: str,
    port: int,
    user: str,
    run_as: str,
    pg_env: Dict[str, str],
) -> str:
    args = pg_conn_args(host, port, user) + ["-d", db, "-At", "-X", "-v", "ON_ERROR_STOP=1", "-c", sql]
    cmd = build_pg_cmd("psql", args, pg_run_as=run_as)
    env = os.environ.copy()
    env.update(pg_env)
    proc = subprocess.run(cmd, env=env, capture_output=True, text=True, check=True)
    return proc.stdout.strip()


def inspect_pg_state(
    *,
    db: str,
    host: str,
    port: int,
    user: str,
    run_as: str,
    pg_env: Dict[str, str],
) -> Dict[str, Any]:
    sql = """
    SELECT json_build_object(
      'xmax', pg_snapshot_xmax(pg_current_snapshot())::text,
      'dml_total', (
        SELECT COALESCE(tup_inserted + tup_updated + tup_deleted, 0)::bigint
        FROM pg_stat_database
        WHERE datname = current_database()
      ),
      'wal_lsn', pg_current_wal_lsn()::text,
      'timeline_id', (SELECT timeline_id FROM pg_control_checkpoint()),
      'server_version_num', current_setting('server_version_num')::int,
      'last_archived_wal', COALESCE((SELECT last_archived_wal FROM pg_stat_archiver), '')
    )::text;
    """
    raw = query_pg_scalar(sql, db=db, host=host, port=port, user=user, run_as=run_as, pg_env=pg_env)
    return json.loads(raw)


def load_local_state(path: Path) -> Dict[str, Any]:
    if not path.is_file():
        return {}
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except json.JSONDecodeError:
        LOG.warning("Corrupt local state %s; ignoring", path)
        return {}


def save_local_state(path: Path, state: Dict[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(f".{path.name}.tmp.{os.getpid()}")
    tmp.write_text(json.dumps(state, ensure_ascii=False, indent=2, sort_keys=True), encoding="utf-8")
    os.chmod(tmp, 0o600)
    os.replace(tmp, path)


def list_spool_wals(spool_dir: Path) -> List[Path]:
    if not spool_dir.is_dir():
        return []
    files = [p for p in spool_dir.iterdir() if p.is_file() and WAL_FILE_RE.match(p.name)]
    return sorted(files, key=lambda p: p.name)


def run_pg_basebackup(
    dst_zst: Path,
    *,
    host: str,
    port: int,
    user: str,
    run_as: str,
    pg_env: Dict[str, str],
) -> None:
    base_args = pg_conn_args(host, port, user) + ["-D", "-", "-Ft", "-X", "fetch", "--checkpoint=fast", "--no-password"]
    cmd = build_pg_cmd("pg_basebackup", base_args, pg_run_as=run_as)
    env = os.environ.copy()
    env.update(pg_env)
    tmp_zst = dst_zst.with_name(f".{dst_zst.name}.part.{os.getpid()}")
    try:
        pg_proc = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env)
        zstd_proc = subprocess.Popen(
            ["zstd", "-T0", "-3", "-q", "-f", "-o", str(tmp_zst)],
            stdin=pg_proc.stdout,
            stderr=subprocess.PIPE,
        )
        assert pg_proc.stdout is not None
        pg_proc.stdout.close()
        _, zstd_err = zstd_proc.communicate()
        _, pg_err = pg_proc.communicate()
        if pg_proc.returncode != 0:
            raise RuntimeError(f"pg_basebackup failed ({pg_proc.returncode}): {pg_err.decode(errors='replace')}")
        if zstd_proc.returncode != 0:
            raise RuntimeError(f"zstd compression failed ({zstd_proc.returncode}): {zstd_err.decode(errors='replace')}")
        os.replace(tmp_zst, dst_zst)
    except Exception:
        tmp_zst.unlink(missing_ok=True)
        raise


def pack_wal_bundle(wal_files: List[Path], dst_zst: Path) -> None:
    dst_zst.parent.mkdir(parents=True, exist_ok=True)
    tmp_zst = dst_zst.with_name(f".{dst_zst.name}.part.{os.getpid()}")
    try:
        names = [p.name for p in wal_files]
        spool_dir = wal_files[0].parent
        tar_proc = subprocess.Popen(
            ["tar", "-C", str(spool_dir), "-cf", "-", *names],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )
        zstd_proc = subprocess.Popen(
            ["zstd", "-T0", "-3", "-q", "-f", "-o", str(tmp_zst)],
            stdin=tar_proc.stdout,
            stderr=subprocess.PIPE,
        )
        assert tar_proc.stdout is not None
        tar_proc.stdout.close()
        _, zstd_err = zstd_proc.communicate()
        _, tar_err = tar_proc.communicate()
        if tar_proc.returncode != 0:
            raise RuntimeError(f"tar WAL bundle failed ({tar_proc.returncode}): {tar_err.decode(errors='replace')}")
        if zstd_proc.returncode != 0:
            raise RuntimeError(f"zstd WAL bundle failed ({zstd_proc.returncode}): {zstd_err.decode(errors='replace')}")
        os.replace(tmp_zst, dst_zst)
    except Exception:
        tmp_zst.unlink(missing_ok=True)
        raise


def upload_legacy_dbs(clients: List[AlistClient], legacy_dir: Path, *, dry_run: bool, errors: Dict[str, str]) -> None:
    if not legacy_dir.is_dir():
        LOG.warning("Legacy backup directory %s does not exist; skipping", legacy_dir)
        return
    files = sorted(p for p in legacy_dir.iterdir() if p.is_file())
    if not files:
        return
    for client in clients:
        try:
            remote_dir = client.remote("legacy-dbs")
            existing = {item["name"]: int(item.get("size", -1)) for item in client.list_dir(remote_dir)}
            for f in files:
                size = f.stat().st_size
                if existing.get(f.name) == size:
                    LOG.info("[%s] Legacy archive already uploaded (%d bytes): %s", client.base_path, size, f.name)
                    continue
                if dry_run:
                    LOG.info("[dry-run] Would upload legacy file %s (%d bytes) -> %s/%s", f.name, size, remote_dir, f.name)
                    continue
                LOG.info("[%s] Uploading legacy archive %s (%d bytes) -> %s/%s", client.base_path, f.name, size, remote_dir, f.name)
                client.put_file(f, f"{remote_dir}/{f.name}")
        except Exception as exc:  # noqa: BLE001
            LOG.error("[%s] Failed uploading legacy archives: %s", client.base_path, exc)
            errors[client.base_path] = str(exc)


def fetch_target_indexes(
    clients: List[AlistClient],
    pg_db: str,
    errors: Dict[str, str],
) -> Dict[str, Tuple[AlistClient, Dict[str, Any]]]:
    loaded: Dict[str, Tuple[AlistClient, Dict[str, Any]]] = {}
    for client in clients:
        try:
            idx_path = client.remote("postgres", "index.json")
            index = client.download_json(idx_path, default={"version": 1, "database": pg_db, "generations": []})
            if not isinstance(index, dict) or not isinstance(index.get("generations"), list):
                index = {"version": 1, "database": pg_db, "generations": []}
            loaded[client.base_path] = (client, index)
        except Exception as exc:  # noqa: BLE001
            LOG.error("[%s] Failed reading postgres/index.json: %s", client.base_path, exc)
            errors[client.base_path] = str(exc)
    return loaded


def cleanup_acknowledged_bundle(pending_dir: Path, spool_dir: Path, meta_path: Path, meta: Dict[str, Any]) -> None:
    for segment in meta["segments"]:
        if isinstance(segment, str) and WAL_FILE_RE.fullmatch(segment):
            (spool_dir / segment).unlink(missing_ok=True)
    (pending_dir / str(meta["bundle_name"])).unlink(missing_ok=True)
    meta_path.unlink(missing_ok=True)


def flush_pending_wals(
    pending_dir: Path,
    loaded: Dict[str, Tuple[AlistClient, Dict[str, Any]]],
    all_target_paths: List[str],
    errors: Dict[str, str],
    *,
    spool_dir: Path,
    dry_run: bool,
) -> None:
    if not pending_dir.is_dir():
        return
    meta_files = sorted(pending_dir.glob("wal_*.meta.json"))
    blocked: set[Tuple[str, str]] = set()
    for meta_path in meta_files:
        try:
            meta = json.loads(meta_path.read_text(encoding="utf-8"))
        except Exception as exc:  # noqa: BLE001
            LOG.error("Cannot read pending WAL manifest %s; retaining files: %s", meta_path, exc)
            errors[str(meta_path)] = str(exc)
            continue
        bundle_name = str(meta.get("bundle_name") or "")
        segments = meta.get("segments")
        gen_id = str(meta.get("generation_id") or "")
        if (Path(bundle_name).name != bundle_name or not bundle_name.startswith("wal_")
                or not bundle_name.endswith(".tar.zst") or not isinstance(segments, list)
                or meta_path.name != bundle_name[:-8] + ".meta.json"
                or not segments or any(not isinstance(s, str) or not WAL_FILE_RE.fullmatch(s) for s in segments)):
            LOG.error("Malformed pending WAL manifest %s; retaining it", meta_path)
            errors[str(meta_path)] = "malformed pending WAL manifest"
            if gen_id:
                blocked.update((target, gen_id) for target in all_target_paths)
            continue
        bundle_path = pending_dir / bundle_name
        if not gen_id or not meta.get("id") or not meta.get("sha256"):
            errors[str(meta_path)] = "incomplete pending WAL manifest"
            if gen_id:
                blocked.update((target, gen_id) for target in all_target_paths)
            continue
        uploaded_targets = set(meta.get("uploaded_targets") or [])
        missing_paths = [p for p in all_target_paths if p not in uploaded_targets]
        if dry_run:
            LOG.info("[dry-run] Pending WAL bundle %s acknowledged by %d/%d targets", bundle_name, len(uploaded_targets), len(all_target_paths))
            continue

        if not missing_paths:
            cleanup_acknowledged_bundle(pending_dir, spool_dir, meta_path, meta)
            continue

        if not bundle_path.is_file() or bundle_path.resolve().parent != pending_dir.resolve():
            LOG.error("Pending WAL bundle %s is missing; retaining manifest %s", bundle_name, meta_path)
            errors[str(meta_path)] = "pending bundle missing"
            blocked.update((target, gen_id) for target in all_target_paths)
            continue

        for target_path in missing_paths:
            pair = loaded.get(target_path)
            if pair is None:
                continue
            client, index = pair
            queue_key = (target_path, gen_id)
            if queue_key in blocked:
                continue
            try:
                remote_wal = client.remote("postgres", "generations", gen_id, "wal", bundle_name)
                candidate = json.loads(json.dumps(index))
                candidate_gen = next((g for g in candidate.get("generations") or [] if g.get("id") == gen_id), None)
                if candidate_gen is None:
                    blocked.add(queue_key)
                    continue
                existing_wals = candidate_gen.setdefault("wals", [])
                entry = next((w for w in existing_wals if w.get("bundle_name") == bundle_name), None)
                segments = list(meta["segments"])
                if entry and (entry.get("sha256") != meta["sha256"] or entry.get("segments") != segments):
                    raise RuntimeError("published WAL metadata conflicts with pending manifest")
                LOG.info("[%s] Retrying pending WAL bundle %s...", target_path, bundle_name)
                client.put_file(bundle_path, remote_wal)
                if entry is None:
                    existing_wals.append(
                        {
                            "id": meta["id"],
                            "bundle_name": bundle_name,
                            "remote_path": remote_wal,
                            "size": int(meta["size"]),
                            "sha256": meta["sha256"],
                            "created_at": meta["created_at"],
                            "segments": segments,
                            "xmax": meta["xmax"],
                            "dml_total": int(meta["dml_total"]),
                        }
                    )
                # An existing entry in a locally loaded index is not an ACK. Persist index on
                # every retry before recording this target as complete.
                client.put_json(candidate, client.remote("postgres", "index.json"))
                index.clear()
                index.update(candidate)
                uploaded_targets.add(target_path)
            except Exception as exc:  # noqa: BLE001
                LOG.error("[%s] Failed uploading pending WAL bundle %s: %s", target_path, bundle_name, exc)
                errors[target_path] = str(exc)
                blocked.add((target_path, gen_id))

        meta["uploaded_targets"] = sorted(uploaded_targets)
        if set(all_target_paths).issubset(uploaded_targets):
            # Persist the final ACK before deleting retry material. A crash during cleanup
            # leaves a fully acknowledged manifest that the next run can clean idempotently.
            save_local_state(meta_path, meta)
            cleanup_acknowledged_bundle(pending_dir, spool_dir, meta_path, meta)
            LOG.info("Pending WAL bundle %s synced to all %d target(s) and cleaned up.", bundle_name, len(all_target_paths))
        else:
            save_local_state(meta_path, meta)


def parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description="HsOJ PostgreSQL incremental backup to multi-target Alist")
    ap.add_argument("--env-file", default=DEFAULT_ENV_FILE)
    ap.add_argument("--alist-path", default="", help="Optional single Alist base path override")
    ap.add_argument("--force-base", action="store_true", help="Force a new full pg_basebackup generation")
    ap.add_argument("--force-wal", action="store_true", help="Force WAL switch/upload even if idle")
    ap.add_argument("--upload-legacy-dbs", action="store_true", help="Upload /var/backups/hsoj/legacy-dbs to Alist")
    ap.add_argument("--legacy-dir", default=DEFAULT_LEGACY_DIR)
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--pg-host", default="")
    ap.add_argument("--pg-port", type=int, default=0)
    ap.add_argument("--pg-user", default="")
    ap.add_argument("--pg-run-as", default="")
    ap.add_argument("--pg-db", default="")
    ap.add_argument("--wal-spool", default="")
    ap.add_argument("--wal-pending-dir", default="")
    ap.add_argument("--state-file", default="")
    ap.add_argument("--lock-file", default=DEFAULT_LOCK_FILE)
    return ap.parse_args()


def main() -> int:
    args = parse_args()
    env = load_env_file(args.env_file)
    clients = AlistClient.from_env_all(env, override_path=args.alist_path)
    if not clients or not clients[0].is_configured():
        LOG.warning("Alist is not configured in %s; skipping backup cleanly", args.env_file)
        return 0

    all_target_paths = [c.base_path for c in clients]
    pg_host = args.pg_host or env_get(env, "PG_HOST", "")
    pg_port = args.pg_port or env_int(env, "PG_PORT", 5432)
    pg_user = args.pg_user or env_get(env, "PG_USER", "postgres")
    pg_run_as = args.pg_run_as if args.pg_run_as != "" else env_get(env, "PG_RUN_AS", "postgres" if os.geteuid() == 0 else "")
    pg_db = args.pg_db or env_get(env, "PG_DB", "hsoj")
    wal_spool = Path(args.wal_spool or env_get(env, "PG_WAL_SPOOL_DIR", DEFAULT_WAL_SPOOL))
    wal_pending = Path(args.wal_pending_dir or env_get(env, "PG_WAL_PENDING_DIR", DEFAULT_WAL_PENDING))
    state_file = Path(args.state_file or env_get(env, "PG_STATE_FILE", DEFAULT_STATE_FILE))
    base_interval_days = env_int(env, "PG_BASE_INTERVAL_DAYS", 7)
    keep_generations = env_int(env, "PG_KEEP_GENERATIONS", 4)

    pg_env: Dict[str, str] = {}
    pg_password = env_get(env, "PGPASSWORD", "")
    if pg_password:
        pg_env["PGPASSWORD"] = pg_password

    try:
        lock_ctx = acquire_flock(args.lock_file)
        lock_ctx.__enter__()
    except LockHeldError as exc:
        LOG.info("%s; exiting cleanly", exc)
        return 0

    target_errors: Dict[str, str] = {}
    try:
        if args.upload_legacy_dbs:
            upload_legacy_dbs(clients, Path(args.legacy_dir), dry_run=args.dry_run, errors=target_errors)

        loaded = fetch_target_indexes(clients, pg_db, target_errors)
        if not loaded:
            LOG.error("All %d Alist target(s) failed; aborting.", len(clients))
            return 1

        # First flush any pending WAL bundles from an earlier partial failure
        flush_pending_wals(wal_pending, loaded, all_target_paths, target_errors, spool_dir=wal_spool, dry_run=args.dry_run)

        pg_info = inspect_pg_state(db=pg_db, host=pg_host, port=pg_port, user=pg_user, run_as=pg_run_as, pg_env=pg_env)
        local_state = load_local_state(state_file)

        # Find newest common or primary active generation
        active_gen_id = str(local_state.get("active_generation") or "")
        if not active_gen_id:
            for _, idx in loaded.values():
                gens = idx.get("generations") or []
                if gens:
                    active_gen_id = str(gens[-1]["id"])
                    break

        need_base = args.force_base or not active_gen_id
        if not need_base:
            for t_path, (_, idx) in loaded.items():
                gens = idx.get("generations") or []
                match = next((g for g in gens if g.get("id") == active_gen_id), None)
                if match is None:
                    LOG.info("[%s] Missing active base generation %s; triggering aligned base backup across targets.", t_path, active_gen_id)
                    need_base = True
                    break
                if int(match.get("timeline_id", -1)) != int(pg_info["timeline_id"]):
                    LOG.info("[%s] Timeline changed (%s -> %s); starting new base generation.", t_path, match.get("timeline_id"), pg_info["timeline_id"])
                    need_base = True
                    break
                created_dt = dt.datetime.fromisoformat(str(match["created_at"]).replace("Z", "+00:00"))
                age = utc_now() - created_dt
                if age >= dt.timedelta(days=base_interval_days):
                    LOG.info("Active generation %s is %.1f days old (>= %d); starting new base generation.", active_gen_id, age.total_seconds() / 86400.0, base_interval_days)
                    need_base = True
                    break

        if need_base:
            now = utc_now()
            gen_id = utc_stamp(now)
            if gen_id == active_gen_id:
                gen_id = f"{gen_id}-r"
            if args.dry_run:
                LOG.info("[dry-run] Would run pg_basebackup for generation %s -> targets: %s", gen_id, ", ".join(loaded.keys()))
                return 1 if target_errors else 0

            with tempfile.TemporaryDirectory(prefix="hsoj-pg-base-") as tmpdir:
                base_file = Path(tmpdir) / "base.tar.zst"
                LOG.info("Running pg_basebackup for generation %s...", gen_id)
                run_pg_basebackup(base_file, host=pg_host, port=pg_port, user=pg_user, run_as=pg_run_as, pg_env=pg_env)
                completed_at = utc_now().isoformat()
                base_sha = sha256_file(base_file)
                base_size = base_file.stat().st_size
                post_info = inspect_pg_state(db=pg_db, host=pg_host, port=pg_port, user=pg_user, run_as=pg_run_as, pg_env=pg_env)

                succeeded_targets: List[str] = []
                for t_path, (client, index) in loaded.items():
                    try:
                        remote_base = client.remote("postgres", "generations", gen_id, "base.tar.zst")
                        LOG.info("[%s] Uploading base backup (%d bytes, sha256=%s...) -> %s", t_path, base_size, base_sha[:12], remote_base)
                        client.put_file(base_file, remote_base)
                        gens = list(index.get("generations") or [])
                        gens.append(
                            {
                                "id": gen_id,
                                "created_at": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
                                "completed_at": completed_at,
                                "timeline_id": int(post_info["timeline_id"]),
                                "server_version_num": int(post_info["server_version_num"]),
                                "start_wal_lsn": pg_info["wal_lsn"],
                                "end_wal_lsn": post_info["wal_lsn"],
                                "base_file": remote_base,
                                "base_size": base_size,
                                "base_sha256": base_sha,
                                "wals": [],
                            }
                        )
                        old_names: List[str] = []
                        pending_gens: set[str] = set()
                        if wal_pending.is_dir():
                            for pending_manifest in wal_pending.glob("wal_*.meta.json"):
                                try:
                                    pending_gens.add(str(json.loads(pending_manifest.read_text(encoding="utf-8")).get("generation_id", "")))
                                except Exception:  # noqa: BLE001
                                    continue
                        if keep_generations > 0 and len(gens) > keep_generations:
                            keep_ids = {str(g.get("id")) for g in gens[-keep_generations:]}
                            keep_ids.update(pending_gens)
                            old_names = [str(g["id"]) for g in gens if g.get("id") not in keep_ids]
                            gens = [g for g in gens if str(g.get("id")) in keep_ids]
                        index["generations"] = gens
                        client.put_json(index, client.remote("postgres", "index.json"))
                        if old_names:
                            LOG.info("[%s] Pruning old PostgreSQL generations: %s", t_path, ", ".join(old_names))
                            client.remove(client.remote("postgres", "generations"), old_names)
                        succeeded_targets.append(t_path)
                    except Exception as exc:  # noqa: BLE001
                        LOG.error("[%s] Failed uploading base generation %s: %s", t_path, gen_id, exc)
                        target_errors[t_path] = str(exc)

            if not succeeded_targets:
                LOG.error("Base generation %s failed on ALL targets.", gen_id)
                return 1

            save_local_state(
                state_file,
                {
                    "active_generation": gen_id,
                    "last_xmax": post_info["xmax"],
                    "last_dml_total": int(post_info["dml_total"]),
                    "last_wal_lsn": post_info["wal_lsn"],
                    "timeline_id": int(post_info["timeline_id"]),
                    "targets": succeeded_targets,
                    "updated_at": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
                },
            )
            LOG.info("Base generation %s synced to %d/%d target(s).", gen_id, len(succeeded_targets), len(clients))
            return 1 if target_errors else 0

        # Hourly incremental WAL check
        last_xmax = str(local_state.get("last_xmax", ""))
        last_dml = local_state.get("last_dml_total")
        current_xmax = str(pg_info["xmax"])
        current_dml = int(pg_info["dml_total"])
        # Historical local uploaded_wals values may predate durable index ACKs. A segment
        # still present in the spool must therefore be considered unconfirmed.
        queued_segments: set[str] = set()
        if wal_pending.is_dir():
            for meta_path in wal_pending.glob("wal_*.meta.json"):
                try:
                    queued_segments.update(json.loads(meta_path.read_text(encoding="utf-8")).get("segments", []))
                except Exception:  # noqa: BLE001
                    LOG.error("Cannot read pending manifest %s; preserving spool", meta_path)
        spool_candidates = [p for p in list_spool_wals(wal_spool) if p.name not in queued_segments]

        if (
            not args.force_wal
            and last_xmax == current_xmax
            and last_dml == current_dml
            and local_state.get("active_generation") == active_gen_id
            and not spool_candidates
        ):
            LOG.info("No database changes since last check (xmax=%s, dml=%d); skipping upload.", current_xmax, current_dml)
            return 1 if target_errors else 0

        if args.dry_run:
            LOG.info(
                "[dry-run] Database changed (xmax %s -> %s, dml %s -> %s); would switch WAL & upload to %s",
                last_xmax,
                current_xmax,
                last_dml,
                current_dml,
                ", ".join(loaded.keys()),
            )
            return 1 if target_errors else 0

        prev_archived = str(pg_info.get("last_archived_wal") or "")
        switched_lsn = query_pg_scalar("SELECT pg_switch_wal()::text;", db=pg_db, host=pg_host, port=pg_port, user=pg_user, run_as=pg_run_as, pg_env=pg_env)
        LOG.info("Changes detected (xmax %s -> %s, dml %s -> %s); switched WAL at %s", last_xmax, current_xmax, last_dml, current_dml, switched_lsn)

        deadline = time.monotonic() + 20.0
        while time.monotonic() < deadline:
            cur_archived = query_pg_scalar(
                "SELECT COALESCE(last_archived_wal, '') FROM pg_stat_archiver;",
                db=pg_db,
                host=pg_host,
                port=pg_port,
                user=pg_user,
                run_as=pg_run_as,
                pg_env=pg_env,
            )
            pending = [p for p in list_spool_wals(wal_spool) if p.name not in queued_segments]
            if cur_archived and cur_archived != prev_archived and (wal_spool / cur_archived).is_file():
                break
            if pending and args.force_wal and time.monotonic() + 18.0 < deadline:
                break
            time.sleep(0.5)

        pending_wals = [p for p in list_spool_wals(wal_spool) if p.name not in queued_segments]
        if not pending_wals:
            LOG.warning("Database changed, but no new WAL segments arrived in %s within timeout; will retry next run", wal_spool)
            return 1 if target_errors else 0

        now = utc_now()
        stamp = utc_stamp(now)
        now_iso = now.strftime("%Y-%m-%dT%H:%M:%SZ")
        first_seg = pending_wals[0].name
        last_seg = pending_wals[-1].name
        bundle_name = f"wal_{stamp}_{first_seg}_{last_seg}.tar.zst"
        wal_pending.mkdir(parents=True, exist_ok=True)
        bundle_path = wal_pending / bundle_name
        pack_wal_bundle(pending_wals, bundle_path)
        bundle_sha = sha256_file(bundle_path)
        bundle_size = bundle_path.stat().st_size

        meta_path = wal_pending / f"wal_{stamp}_{first_seg}_{last_seg}.meta.json"
        manifest = {
            "id": stamp,
            "bundle_name": bundle_name,
            "generation_id": active_gen_id,
            "size": bundle_size,
            "sha256": bundle_sha,
            "created_at": now_iso,
            "segments": [p.name for p in pending_wals],
            "xmax": current_xmax,
            "dml_total": current_dml,
            "uploaded_targets": [],
        }
        try:
            save_local_state(meta_path, manifest)
        except Exception:
            bundle_path.unlink(missing_ok=True)
            raise

        flush_pending_wals(wal_pending, loaded, all_target_paths, target_errors, spool_dir=wal_spool, dry_run=False)

        save_local_state(
            state_file,
            {
                "active_generation": active_gen_id,
                "last_xmax": current_xmax,
                "last_dml_total": current_dml,
                "last_wal_lsn": switched_lsn,
                "timeline_id": int(pg_info["timeline_id"]),
                "updated_at": now_iso,
            },
        )
        return 1 if target_errors else 0
    finally:
        lock_ctx.__exit__(None, None, None)


if __name__ == "__main__":
    raise SystemExit(main())
