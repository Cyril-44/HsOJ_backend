#!/usr/bin/env python3
"""Daily incremental MinIO backup to multi-target Alist via SQLite manifest + chunked .tar.zst packs."""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import tarfile
import tempfile
from contextlib import closing
from pathlib import Path
from typing import Any, Dict, List, Tuple

import boto3
from botocore.config import Config

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from alist_client import AlistClient, normalize_remote_path  # noqa: E402
from common import (  # noqa: E402
    DEFAULT_ENV_FILE,
    LockHeldError,
    acquire_flock,
    env_get,
    env_int,
    load_env_file,
    load_minio_config,
    setup_logging,
    sha256_file,
    utc_now,
    utc_stamp,
)

LOG = setup_logging("hsoj-minio-backup")

DEFAULT_MANIFEST_DB = "/var/lib/hsoj-backup/minio-manifest.db"
DEFAULT_LOCK_FILE = "/run/lock/hsoj-minio-backup.lock"
KEEP_MANIFEST_SNAPSHOTS = 7


def namespace_parts(namespace: str) -> List[str]:
    if not namespace or namespace.startswith("/") or namespace.endswith("/") or "\\" in namespace:
        raise ValueError("--namespace must be a relative slash-separated path")
    parts = namespace.split("/")
    if any(not part or part in (".", "..") for part in parts):
        raise ValueError("--namespace cannot contain empty, '.' or '..' path segments")
    return parts


def manifest_selection_error(
    manifest_path: Path,
    configured_manifest_path: Path,
    bucket: str,
    configured_bucket: str,
    namespace: str,
) -> Optional[str]:
    is_override = bucket != configured_bucket or namespace != "minio"
    if is_override and manifest_path.resolve() == configured_manifest_path.resolve():
        return "A bucket or namespace override cannot use the configured main manifest path; choose a separate --manifest-db"
    return None


def init_db(conn: sqlite3.Connection, fallback_base_path: str, bucket: str, namespace: str) -> None:
    existing_tables = {
        str(row[0]) for row in conn.execute("SELECT name FROM sqlite_master WHERE type='table'")
    }
    if namespace != "minio" and "backup_identity" not in existing_tables:
        for table in ("objects", "packs"):
            if table in existing_tables and conn.execute(f"SELECT 1 FROM {table} LIMIT 1").fetchone():
                raise RuntimeError(
                    "Legacy manifest contains backup rows but has no bucket/namespace identity; "
                    "custom namespaces require a new --manifest-db"
                )
    conn.execute("PRAGMA journal_mode=WAL;")
    conn.execute(
        """
        CREATE TABLE IF NOT EXISTS objects (
          key TEXT PRIMARY KEY,
          etag TEXT NOT NULL,
          size INTEGER NOT NULL,
          last_modified TEXT NOT NULL,
          content_type TEXT NOT NULL DEFAULT 'application/octet-stream',
          pack_id TEXT NOT NULL,
          pack_remote_path TEXT NOT NULL,
          updated_at TEXT NOT NULL,
          deleted_at TEXT
        );
        """
    )
    conn.execute(
        """
        CREATE TABLE IF NOT EXISTS packs (
          pack_id TEXT PRIMARY KEY,
          run_id TEXT NOT NULL,
          remote_path TEXT NOT NULL,
          object_count INTEGER NOT NULL,
          raw_bytes INTEGER NOT NULL,
          compressed_bytes INTEGER NOT NULL,
          sha256 TEXT NOT NULL,
          created_at TEXT NOT NULL
        );
        """
    )
    conn.execute(
        """
        CREATE TABLE IF NOT EXISTS pack_uploads (
          pack_id TEXT NOT NULL,
          target_base_path TEXT NOT NULL,
          remote_path TEXT NOT NULL,
          compressed_bytes INTEGER NOT NULL,
          sha256 TEXT NOT NULL,
          uploaded_at TEXT NOT NULL,
          PRIMARY KEY (pack_id, target_base_path)
        );
        """
    )
    conn.execute(
        """
        CREATE TABLE IF NOT EXISTS runs (
          run_id TEXT PRIMARY KEY,
          started_at TEXT NOT NULL,
          finished_at TEXT,
          added_or_updated INTEGER NOT NULL DEFAULT 0,
          deleted_count INTEGER NOT NULL DEFAULT 0,
          pack_count INTEGER NOT NULL DEFAULT 0,
          manifest_remote_path TEXT
        );
        """
    )
    conn.execute("CREATE TABLE IF NOT EXISTS published_targets (target TEXT PRIMARY KEY)")
    conn.execute("CREATE TABLE IF NOT EXISTS backup_identity (bucket TEXT NOT NULL);")
    identity_columns = {str(row[1]) for row in conn.execute("PRAGMA table_info(backup_identity)")}
    if "namespace" not in identity_columns:
        conn.execute("ALTER TABLE backup_identity ADD COLUMN namespace TEXT NOT NULL DEFAULT 'minio'")
    identities = [(str(row[0]), str(row[1])) for row in conn.execute("SELECT bucket, namespace FROM backup_identity")]
    if identities and identities != [(bucket, namespace)]:
        raise RuntimeError(
            f"Manifest is bound to bucket/namespace {identities[0]!r}, not {(bucket, namespace)!r}; "
            "choose a separate --manifest-db"
        )
    if not identities:
        conn.execute("INSERT INTO backup_identity (bucket, namespace) VALUES (?, ?)", (bucket, namespace))
    conn.commit()

    # Auto-migrate legacy single-target rows into pack_uploads without re-uploading existing packs
    cnt_uploads = int(conn.execute("SELECT count(*) FROM pack_uploads").fetchone()[0])
    cnt_packs = int(conn.execute("SELECT count(*) FROM packs").fetchone()[0])
    if cnt_uploads == 0 and cnt_packs > 0:
        LOG.info("Migrating %d existing pack record(s) into multi-target pack_uploads...", cnt_packs)
        with conn:
            for pack_id, remote_path, comp_bytes, sha, created_at in conn.execute(
                "SELECT pack_id, remote_path, compressed_bytes, sha256, created_at FROM packs"
            ).fetchall():
                norm_remote = normalize_remote_path(str(remote_path))
                marker = "/minio/packs/"
                if marker in norm_remote:
                    base_p = normalize_remote_path(norm_remote.split(marker, 1)[0] or "/")
                else:
                    base_p = normalize_remote_path(fallback_base_path)
                conn.execute(
                    """
                    INSERT OR IGNORE INTO pack_uploads
                    (pack_id, target_base_path, remote_path, compressed_bytes, sha256, uploaded_at)
                    VALUES (?, ?, ?, ?, ?, ?)
                    """,
                    (pack_id, base_p, norm_remote, int(comp_bytes), str(sha), str(created_at)),
                )


def create_s3_client(minio_cfg: Dict[str, Any]):
    return boto3.client(
        "s3",
        endpoint_url=str(minio_cfg["endpoint_url"]),
        aws_access_key_id=str(minio_cfg["access_key"]),
        aws_secret_access_key=str(minio_cfg["secret_key"]),
        config=Config(signature_version="s3v4", s3={"addressing_style": "path"}),
    )


def list_live_objects(s3_client, bucket: str) -> Dict[str, Dict[str, Any]]:
    live: Dict[str, Dict[str, Any]] = {}
    paginator = s3_client.get_paginator("list_objects_v2")
    for page in paginator.paginate(Bucket=bucket):
        for item in page.get("Contents") or []:
            key = str(item["Key"])
            etag = str(item.get("ETag") or "").strip('"')
            size = int(item.get("Size") or 0)
            last_modified = item["LastModified"].astimezone().isoformat() if item.get("LastModified") else ""
            live[key] = {
                "key": key,
                "etag": etag,
                "size": size,
                "last_modified": last_modified,
            }
    return live


def chunk_batches(items: List[Dict[str, Any]], max_bytes: int) -> List[List[Dict[str, Any]]]:
    batches: List[List[Dict[str, Any]]] = []
    cur: List[Dict[str, Any]] = []
    cur_bytes = 0
    for item in items:
        sz = max(1, int(item["size"]))
        if cur and cur_bytes + sz > max_bytes:
            batches.append(cur)
            cur = []
            cur_bytes = 0
        cur.append(item)
        cur_bytes += sz
        if cur_bytes >= max_bytes:
            batches.append(cur)
            cur = []
            cur_bytes = 0
    if cur:
        batches.append(cur)
    return batches


def build_and_compress_pack(
    s3_client,
    bucket: str,
    batch: List[Dict[str, Any]],
    pack_id: str,
    dst_zst: Path,
) -> Tuple[List[Dict[str, Any]], int]:
    with tempfile.TemporaryDirectory(prefix="hsoj-minio-pack-") as tmpdir:
        tmp = Path(tmpdir)
        raw_tar = tmp / f"{pack_id}.tar"
        obj_tmp = tmp / "obj.bin"
        meta_entries: List[Dict[str, Any]] = []
        total_raw = 0

        with tarfile.open(raw_tar, "w") as tf:
            for item in batch:
                key = item["key"]
                resp = s3_client.get_object(Bucket=bucket, Key=key)
                content_type = str(resp.get("ContentType") or "application/octet-stream")
                user_metadata = {
                    str(k).lower(): str(v)
                    for k, v in (resp.get("Metadata") or {}).items()
                    if str(k).lower().startswith("hsoj-")
                }
                body = resp["Body"]
                digest = hashlib.sha256()
                actual_size = 0
                try:
                    with open(obj_tmp, "wb") as out:
                        for chunk in body.iter_chunks(chunk_size=1024 * 1024):
                            if chunk:
                                out.write(chunk)
                                digest.update(chunk)
                                actual_size += len(chunk)
                finally:
                    body.close()

                arcname = f"objects/{key.lstrip('/')}"
                ti = tf.gettarinfo(str(obj_tmp), arcname=arcname)
                ti.size = actual_size
                with open(obj_tmp, "rb") as fh:
                    tf.addfile(ti, fh)
                obj_tmp.unlink(missing_ok=True)

                total_raw += actual_size
                meta_entries.append(
                    {
                        "key": key,
                        "arcname": arcname,
                        "etag": item["etag"],
                        "size": actual_size,
                        "last_modified": item["last_modified"],
                        "content_type": content_type,
                        "user_metadata": user_metadata,
                        "sha256": digest.hexdigest(),
                    }
                )

            meta_bytes = ("\n".join(json.dumps(e, ensure_ascii=False) for e in meta_entries) + "\n").encode("utf-8")
            meta_file = tmp / "metadata.jsonl"
            meta_file.write_bytes(meta_bytes)
            tf.add(str(meta_file), arcname="metadata.jsonl")

        tmp_zst = dst_zst.with_name(f".{dst_zst.name}.part.{os.getpid()}")
        subprocess.run(
            ["zstd", "-T0", "-3", "-q", "-f", "-o", str(tmp_zst), str(raw_tar)],
            check=True,
        )
        raw_tar.unlink(missing_ok=True)
        os.replace(tmp_zst, dst_zst)
        return meta_entries, total_raw


def pending_backfill_packs(conn: sqlite3.Connection, target_base_path: str) -> List[Tuple[str, str]]:
    rows = conn.execute(
        """
        SELECT p.pack_id, p.created_at
        FROM packs p
        WHERE EXISTS (
          SELECT 1 FROM objects o WHERE o.pack_id = p.pack_id AND o.deleted_at IS NULL
        )
        AND NOT EXISTS (
          SELECT 1 FROM pack_uploads u WHERE u.pack_id = p.pack_id AND u.target_base_path = ?
        )
        ORDER BY p.created_at, p.pack_id
        """,
        (target_base_path,),
    ).fetchall()
    return [(str(r[0]), str(r[1])) for r in rows]


def sync_manifest_to_client(
    client: AlistClient,
    *,
    bucket: str,
    run_id: str,
    date_dir: str,
    now_iso: str,
    db_zst: Path,
    db_size: int,
    db_sha: str,
    run_manifest: Optional[Dict[str, Any]],
    runs_summary: List[Dict[str, Any]],
    namespace: str = "minio",
) -> None:
    ns_parts = namespace_parts(namespace)
    manifests_dir = client.remote(*ns_parts, "manifests")
    if run_manifest is not None:
        client.put_json(run_manifest, client.remote(*ns_parts, "manifests", f"{run_id}.json"))

    ver_db_name = f"manifest_{run_id}.db.zst"
    ver_db_remote = client.remote(*ns_parts, "manifests", ver_db_name)
    client.put_file(db_zst, ver_db_remote)

    remote_db_zst = client.remote(*ns_parts, "manifest.db.zst")
    client.put_file(db_zst, remote_db_zst)

    index = {
        "version": 1,
        "bucket": bucket,
        "target_base_path": client.base_path,
        "latest_run_id": run_id,
        "manifest_db": {
            "remote_path": remote_db_zst,
            "versioned_remote_path": ver_db_remote,
            "size": db_size,
            "sha256": db_sha,
            "updated_at": now_iso,
        },
        "runs": runs_summary,
    }
    client.put_json(index, client.remote(*ns_parts, "index.json"))

    # Prune older versioned manifest DB snapshots beyond KEEP_MANIFEST_SNAPSHOTS
    existing_items = client.list_dir(manifests_dir)
    ver_names = sorted(
        item["name"]
        for item in existing_items
        if item["name"].startswith("manifest_") and item["name"].endswith(".db.zst")
    )
    if len(ver_names) > KEEP_MANIFEST_SNAPSHOTS:
        client.remove(manifests_dir, ver_names[:-KEEP_MANIFEST_SNAPSHOTS])


def parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description="HsOJ MinIO daily incremental backup to multi-target Alist")
    ap.add_argument("--env-file", default=DEFAULT_ENV_FILE)
    ap.add_argument("--alist-path", default="", help="Optional single Alist base path override")
    ap.add_argument("--bucket", default="", help="Override MinIO bucket name")
    ap.add_argument("--namespace", default="minio", help="Alist namespace root (default: minio)")
    ap.add_argument("--manifest-db", default="")
    ap.add_argument("--max-pack-mb", type=int, default=0)
    ap.add_argument("--lock-file", default=DEFAULT_LOCK_FILE)
    ap.add_argument("--dry-run", action="store_true")
    return ap.parse_args()


def main() -> int:
    args = parse_args()
    env = load_env_file(args.env_file)
    clients = AlistClient.from_env_all(env, override_path=args.alist_path)
    if not clients or not clients[0].is_configured():
        LOG.warning("Alist is not configured in %s; skipping MinIO backup cleanly", args.env_file)
        return 0

    minio_cfg = load_minio_config(env)
    bucket = args.bucket or str(minio_cfg["bucket"])
    configured_bucket = str(minio_cfg["bucket"])
    try:
        ns_parts = namespace_parts(args.namespace)
    except ValueError as exc:
        LOG.error("%s", exc)
        return 2
    if bucket != configured_bucket and args.namespace == "minio":
        LOG.error("A non-default --bucket requires a distinct --namespace")
        return 2
    if (bucket != configured_bucket or args.namespace != "minio") and not args.manifest_db:
        LOG.error("A non-default --bucket or --namespace requires a dedicated --manifest-db")
        return 2
    if not minio_cfg["access_key"] or not minio_cfg["secret_key"]:
        LOG.error("MinIO credentials are missing; configure /etc/hsoj/backup.env or MINIO_CONFIG_YAML")
        return 1

    configured_manifest_path = Path(env_get(env, "MINIO_MANIFEST_DB", DEFAULT_MANIFEST_DB))
    manifest_path = Path(args.manifest_db or configured_manifest_path)
    manifest_error = manifest_selection_error(
        manifest_path,
        configured_manifest_path,
        bucket,
        configured_bucket,
        args.namespace,
    )
    if manifest_error:
        LOG.error("%s", manifest_error)
        return 2
    max_pack_mb = args.max_pack_mb or env_int(env, "MINIO_MAX_PACK_MB", 512)
    max_pack_bytes = max(1, max_pack_mb) * 1024 * 1024

    try:
        lock_file = args.lock_file
        if (bucket != configured_bucket or args.namespace != "minio") and lock_file == DEFAULT_LOCK_FILE:
            lock_file = str(Path(DEFAULT_LOCK_FILE).with_name(f"hsoj-minio-backup-{bucket}.lock"))
        lock_ctx = acquire_flock(lock_file)
        lock_ctx.__enter__()
    except LockHeldError as exc:
        LOG.info("%s; exiting cleanly", exc)
        return 0

    target_errors: Dict[str, str] = {}
    try:
        manifest_path.parent.mkdir(parents=True, exist_ok=True)
        conn = sqlite3.connect(str(manifest_path), timeout=60.0)
        init_db(conn, clients[0].base_path, bucket, args.namespace)

        s3 = create_s3_client(minio_cfg)
        LOG.info("Scanning MinIO bucket '%s' at %s...", bucket, minio_cfg["endpoint_url"])
        live = list_live_objects(s3, bucket)
        LOG.info("Found %d live objects in MinIO.", len(live))

        known: Dict[str, Tuple[str, int, str | None]] = {}
        for row in conn.execute("SELECT key, etag, size, deleted_at FROM objects"):
            known[row[0]] = (row[1], int(row[2]), row[3])

        to_pack: List[Dict[str, Any]] = []
        for key in sorted(live.keys()):
            obj = live[key]
            prev = known.get(key)
            if prev is None or prev[2] is not None or prev[0] != obj["etag"] or prev[1] != obj["size"]:
                to_pack.append(obj)

        deleted_keys = sorted(
            k for k, (_, _, deleted_at) in known.items() if deleted_at is None and k not in live
        )

        backfill_by_target: Dict[str, List[Tuple[str, str]]] = {
            c.base_path: pending_backfill_packs(conn, c.base_path) for c in clients
        }
        any_backfill = any(backfill_by_target.values())

        # Only index publication acknowledges a target. Reopening an unacknowledged
        # manifest retries publication even when all object packs are present.
        published = {row[0] for row in conn.execute("SELECT target FROM published_targets")}
        dirty_targets = {c.base_path for c in clients if c.base_path not in published}
        if not to_pack and not deleted_keys and not any_backfill and not dirty_targets:
            LOG.info("No MinIO changes detected across all %d target(s) (%d live objects match manifest); skipping upload.", len(clients), len(live))
            conn.close()
            return 0

        batches = chunk_batches(to_pack, max_pack_bytes) if to_pack else []
        LOG.info(
            "Delta summary: to_pack=%d objects (%d bytes across %d pack(s)), deleted=%d objects; backfill=%s",
            len(to_pack),
            sum(o["size"] for o in to_pack),
            len(batches),
            len(deleted_keys),
            {k: len(v) for k, v in backfill_by_target.items()},
        )
        if args.dry_run:
            conn.close()
            return 0

        now = utc_now()
        run_id = utc_stamp(now)
        date_dir = now.strftime("%Y-%m-%d")
        now_iso = now.strftime("%Y-%m-%dT%H:%M:%SZ")

        uploaded_packs_primary: List[Dict[str, Any]] = []

        if to_pack or deleted_keys:
            conn.execute("INSERT INTO runs (run_id, started_at) VALUES (?, ?)", (run_id, now_iso))
            conn.commit()

            with tempfile.TemporaryDirectory(prefix="hsoj-minio-zst-") as workdir:
                work = Path(workdir)
                for idx, batch in enumerate(batches, 1):
                    pack_id = f"{run_id}_pack_{idx:04d}"
                    pack_file = work / f"{pack_id}.tar.zst"
                    LOG.info("Packing new batch %d/%d (%d objects)...", idx, len(batches), len(batch))
                    entries, raw_bytes = build_and_compress_pack(s3, bucket, batch, pack_id, pack_file)
                    comp_size = pack_file.stat().st_size
                    pack_sha = sha256_file(pack_file)

                    ok_targets: List[Tuple[str, str]] = []
                    for client in clients:
                        try:
                            remote_pack = client.remote(*ns_parts, "packs", date_dir, f"{pack_id}.tar.zst")
                            LOG.info("[%s] Uploading %s (%d bytes, raw=%d) -> %s", client.base_path, pack_id, comp_size, raw_bytes, remote_pack)
                            client.put_file(pack_file, remote_pack)
                            ok_targets.append((client.base_path, remote_pack))
                        except Exception as exc:  # noqa: BLE001
                            LOG.error("[%s] Failed uploading %s: %s", client.base_path, pack_id, exc)
                            target_errors[client.base_path] = str(exc)

                    pack_file.unlink(missing_ok=True)
                    if not ok_targets:
                        raise RuntimeError(f"Pack {pack_id} failed on ALL {len(clients)} Alist target(s)")

                    primary_remote = ok_targets[0][1]
                    uploaded_packs_primary.append(
                        {
                            "pack_id": pack_id,
                            "remote_path": primary_remote,
                            "object_count": len(entries),
                            "raw_bytes": raw_bytes,
                            "compressed_bytes": comp_size,
                            "sha256": pack_sha,
                            "created_at": now_iso,
                        }
                    )

                    with conn:
                        conn.execute("DELETE FROM published_targets")
                        conn.execute(
                            """
                            INSERT INTO packs (pack_id, run_id, remote_path, object_count, raw_bytes, compressed_bytes, sha256, created_at)
                            VALUES (?, ?, ?, ?, ?, ?, ?, ?)
                            """,
                            (pack_id, run_id, primary_remote, len(entries), raw_bytes, comp_size, pack_sha, now_iso),
                        )
                        for t_base, r_path in ok_targets:
                            conn.execute(
                                """
                                INSERT OR REPLACE INTO pack_uploads
                                (pack_id, target_base_path, remote_path, compressed_bytes, sha256, uploaded_at)
                                VALUES (?, ?, ?, ?, ?, ?)
                                """,
                                (pack_id, t_base, r_path, comp_size, pack_sha, now_iso),
                            )
                        conn.executemany(
                            """
                            INSERT INTO objects (key, etag, size, last_modified, content_type, pack_id, pack_remote_path, updated_at, deleted_at)
                            VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL)
                            ON CONFLICT(key) DO UPDATE SET
                              etag = excluded.etag,
                              size = excluded.size,
                              last_modified = excluded.last_modified,
                              content_type = excluded.content_type,
                              pack_id = excluded.pack_id,
                              pack_remote_path = excluded.pack_remote_path,
                              updated_at = excluded.updated_at,
                              deleted_at = NULL
                            """,
                            [
                                (
                                    e["key"],
                                    e["etag"],
                                    e["size"],
                                    e["last_modified"],
                                    e["content_type"],
                                    pack_id,
                                    primary_remote,
                                    now_iso,
                                )
                                for e in entries
                            ],
                        )

            if deleted_keys:
                with conn:
                    conn.execute("DELETE FROM published_targets")
                    conn.executemany(
                        "UPDATE objects SET deleted_at = ?, updated_at = ? WHERE key = ?",
                        [(now_iso, now_iso, k) for k in deleted_keys],
                    )
            dirty_targets.update(client.base_path for client in clients)

            finished_iso = utc_now().strftime("%Y-%m-%dT%H:%M:%SZ")
            with conn:
                conn.execute(
                    """
                    UPDATE runs
                    SET finished_at = ?, added_or_updated = ?, deleted_count = ?, pack_count = ?, manifest_remote_path = ?
                    WHERE run_id = ?
                    """,
                    (finished_iso, len(to_pack), len(deleted_keys), len(uploaded_packs_primary), f"{'/'.join(ns_parts)}/manifests/{run_id}.json", run_id),
                )

        # Backfill historical missing packs to any newly added or previously failed targets
        with tempfile.TemporaryDirectory(prefix="hsoj-minio-backfill-") as bf_dir:
            bf_work = Path(bf_dir)
            for client in clients:
                missing_list = pending_backfill_packs(conn, client.base_path)
                if not missing_list:
                    continue
                LOG.info("[%s] Backfilling %d historical pack(s)...", client.base_path, len(missing_list))
                for b_idx, (pack_id, pack_created_at) in enumerate(missing_list, 1):
                    rows = conn.execute(
                        "SELECT key, etag, size, last_modified FROM objects WHERE pack_id = ? AND deleted_at IS NULL ORDER BY key",
                        (pack_id,),
                    ).fetchall()
                    live_items = [
                        {
                            "key": str(r[0]),
                            "etag": str(r[1]),
                            "size": int(r[2]),
                            "last_modified": str(r[3]),
                        }
                        for r in rows
                        if str(r[0]) in live
                    ]
                    if not live_items:
                        continue
                    pack_date = pack_created_at[:10] if len(pack_created_at) >= 10 else date_dir
                    pack_file = bf_work / f"{pack_id}.tar.zst"
                    try:
                        _, _ = build_and_compress_pack(s3, bucket, live_items, pack_id, pack_file)
                        comp_size = pack_file.stat().st_size
                        pack_sha = sha256_file(pack_file)
                        remote_pack = client.remote(*ns_parts, "packs", pack_date, f"{pack_id}.tar.zst")
                        LOG.info("[%s] Backfill %d/%d: %s (%d bytes) -> %s", client.base_path, b_idx, len(missing_list), pack_id, comp_size, remote_pack)
                        client.put_file(pack_file, remote_pack)
                        with conn:
                            conn.execute("DELETE FROM published_targets WHERE target = ?", (client.base_path,))
                            conn.execute(
                                """
                                INSERT OR REPLACE INTO pack_uploads
                                (pack_id, target_base_path, remote_path, compressed_bytes, sha256, uploaded_at)
                                VALUES (?, ?, ?, ?, ?, ?)
                                """,
                                (pack_id, client.base_path, remote_pack, comp_size, pack_sha, utc_now().strftime("%Y-%m-%dT%H:%M:%SZ")),
                            )
                        dirty_targets.add(client.base_path)
                    except Exception as exc:  # noqa: BLE001
                        LOG.error("[%s] Backfill failed on %s: %s", client.base_path, pack_id, exc)
                        target_errors[client.base_path] = str(exc)
                        dirty_targets.discard(client.base_path)  # never advertise incomplete packs
                        break
                    finally:
                        pack_file.unlink(missing_ok=True)

        runs_summary = [
            {
                "run_id": str(r[0]),
                "date": str(r[1])[:10],
                "created_at": str(r[1]),
                "added_or_updated": int(r[2]),
                "deleted_count": int(r[3]),
                "pack_count": int(r[4]),
            }
            for r in conn.execute(
                "SELECT run_id, started_at, added_or_updated, deleted_count, pack_count FROM runs ORDER BY started_at"
            ).fetchall()
        ]
        conn.execute("PRAGMA wal_checkpoint(TRUNCATE);")
        conn.close()

        # Sync manifest DB + versioned snapshot + index.json to updated targets (or any target missing index.json)
        if dirty_targets:
            run_manifest_payload = (
                {
                    "run_id": run_id,
                    "date": date_dir,
                    "bucket": bucket,
                    "created_at": now_iso,
                    "added_or_updated_count": len(to_pack),
                    "deleted_count": len(deleted_keys),
                    "deleted_keys": deleted_keys,
                    "packs": uploaded_packs_primary,
                }
                if (to_pack or deleted_keys)
                else None
            )
            with tempfile.TemporaryDirectory(prefix="hsoj-minio-idx-") as tmpdir:
                tmp = Path(tmpdir)
                db_copy = tmp / "manifest.db"
                shutil.copy2(manifest_path, db_copy)
                db_zst = tmp / "manifest.db.zst"
                subprocess.run(["zstd", "-T0", "-3", "-q", "-f", "-o", str(db_zst), str(db_copy)], check=True)
                db_sha = sha256_file(db_zst)
                db_size = db_zst.stat().st_size

                for client in clients:
                    if client.base_path not in dirty_targets:
                        continue
                    try:
                        sync_manifest_to_client(
                            client,
                            bucket=bucket,
                            run_id=run_id,
                            date_dir=date_dir,
                            now_iso=utc_now().strftime("%Y-%m-%dT%H:%M:%SZ"),
                            db_zst=db_zst,
                            db_size=db_size,
                            db_sha=db_sha,
                            run_manifest=run_manifest_payload,
                            runs_summary=runs_summary,
                            namespace=args.namespace,
                        )
                        with closing(sqlite3.connect(manifest_path, isolation_level=None)) as ack:
                            ack.execute("INSERT INTO published_targets VALUES (?)", (client.base_path,))
                    except Exception as exc:  # noqa: BLE001
                        LOG.error("[%s] Failed syncing MinIO manifest/index: %s", client.base_path, exc)
                        target_errors[client.base_path] = str(exc)

        LOG.info("MinIO backup cycle finished (%d target error(s)).", len(target_errors))
        return 1 if target_errors else 0
    finally:
        lock_ctx.__exit__(None, None, None)


if __name__ == "__main__":
    raise SystemExit(main())
