#!/usr/bin/env python3
"""MinIO incremental backup restore tool from multi-target Alist."""

from __future__ import annotations

import argparse
import hashlib
import json
import sqlite3
import subprocess
import sys
import tarfile
import tempfile
from collections import defaultdict
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from alist_client import AlistClient, normalize_remote_path  # noqa: E402
from common import (  # noqa: E402
    DEFAULT_ENV_FILE,
    load_env_file,
    load_minio_config,
    setup_logging,
)

LOG = setup_logging("hsoj-minio-restore")


def create_s3_client(minio_cfg: Dict[str, Any]):
    return boto3.client(
        "s3",
        endpoint_url=str(minio_cfg["endpoint_url"]),
        aws_access_key_id=str(minio_cfg["access_key"]),
        aws_secret_access_key=str(minio_cfg["secret_key"]),
        config=Config(signature_version="s3v4", s3={"addressing_style": "path"}),
    )


def ensure_bucket(s3_client, bucket: str) -> None:
    try:
        s3_client.head_bucket(Bucket=bucket)
    except ClientError:
        LOG.info("Creating bucket '%s'...", bucket)
        s3_client.create_bucket(Bucket=bucket)


def list_existing_objects(s3_client, bucket: str) -> Dict[str, int]:
    existing: Dict[str, int] = {}
    paginator = s3_client.get_paginator("list_objects_v2")
    for page in paginator.paginate(Bucket=bucket):
        for item in page.get("Contents") or []:
            existing[str(item["Key"])] = int(item.get("Size") or 0)
    return existing


def load_available_minio_targets(clients: List[AlistClient], namespace: str = "minio") -> List[Tuple[AlistClient, Dict[str, Any]]]:
    available: List[Tuple[AlistClient, Dict[str, Any]]] = []
    if not namespace or namespace.startswith("/") or namespace.endswith("/") or "\\" in namespace:
        raise ValueError("--namespace must be a relative slash-separated path")
    namespace_parts = namespace.split("/")
    if any(not part or part in (".", "..") for part in namespace_parts):
        raise ValueError("--namespace cannot contain empty, '.' or '..' path segments")
    for client in clients:
        try:
            idx = client.download_json(client.remote(*namespace_parts, "index.json"), default=None)
            if idx and isinstance(idx, dict) and (idx.get("manifest_db") or {}).get("remote_path"):
                available.append((client, idx))
            else:
                LOG.warning("[%s] No valid %s/index.json found.", client.base_path, namespace)
        except Exception as exc:  # noqa: BLE001
            LOG.warning("[%s] Failed querying %s/index.json: %s", client.base_path, namespace, exc)
    return available


def download_manifest_with_failover(
    available: List[Tuple[AlistClient, Dict[str, Any]]],
    dst_zst: Path,
) -> Tuple[AlistClient, Dict[str, Any]]:
    last_err: Optional[Exception] = None
    for client, idx in available:
        info = idx.get("manifest_db") or {}
        for path_key in ("remote_path", "versioned_remote_path"):
            r_path = info.get(path_key)
            if not r_path:
                continue
            try:
                LOG.info("[%s] Downloading & verifying %s...", client.base_path, r_path)
                client.download_file(str(r_path), dst_zst, expected_sha256=info.get("sha256"))
                return client, idx
            except Exception as exc:  # noqa: BLE001
                last_err = exc
                LOG.warning("[%s] Failed downloading %s (%s); trying fallback...", client.base_path, r_path, exc)
    raise RuntimeError(f"Failed downloading manifest.db.zst from all Alist targets: {last_err}") from last_err


def download_pack_with_failover(
    candidates: List[Tuple[AlistClient, str, Optional[str]]],
    dst_zst: Path,
    pack_id: str,
) -> None:
    last_err: Optional[Exception] = None
    for client, remote_path, expected_sha in candidates:
        try:
            LOG.info("[%s] Downloading pack %s (%s)...", client.base_path, pack_id, remote_path)
            client.download_file(remote_path, dst_zst, expected_sha256=expected_sha)
            return
        except Exception as exc:  # noqa: BLE001
            last_err = exc
            LOG.warning("[%s] Pack %s download failed (%s); failing over if possible...", client.base_path, pack_id, exc)
    raise RuntimeError(f"Failed downloading pack {pack_id} from all Alist targets: {last_err}") from last_err


def parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description="HsOJ MinIO restore tool from multi-target Alist")
    ap.add_argument("--env-file", default=DEFAULT_ENV_FILE)
    ap.add_argument("--alist-path", default="", help="Optional specific Alist base path to restore from")
    ap.add_argument("--namespace", default="minio", help="Alist namespace root (default: minio)")
    ap.add_argument("--list", action="store_true", help="List available backup runs from Alist index.json")
    ap.add_argument("--target-bucket", default="", help="Destination MinIO bucket")
    ap.add_argument("--prefix", default="", help="Optional object key prefix filter")
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--yes", action="store_true")
    return ap.parse_args()


def main() -> int:
    args = parse_args()
    env = load_env_file(args.env_file)
    clients = AlistClient.from_env_all(env, override_path=args.alist_path)
    if not clients or not clients[0].is_configured():
        LOG.error("Alist is not configured in %s", args.env_file)
        return 1

    try:
        available = load_available_minio_targets(clients, args.namespace)
    except ValueError as exc:
        LOG.error("%s", exc)
        return 2
    if not available:
        LOG.error("No valid MinIO backups found across %d Alist target(s).", len(clients))
        return 1

    if args.list:
        for client, idx in available:
            print(f"=== Target: {client.base_path} | Bucket: {idx.get('bucket')} | Latest run: {idx.get('latest_run_id')} ===")
            for r in idx.get("runs") or []:
                print(
                    f"  - run={r['run_id']}  date={r['date']}  "
                    f"added/updated={r['added_or_updated']}  deleted={r['deleted_count']}  packs={r['pack_count']}"
                )
        return 0

    buckets = {str(idx.get("bucket") or "") for _, idx in available}
    if len(buckets) != 1 or not next(iter(buckets)):
        LOG.error("Backup indexes in namespace %r disagree on bucket: %s", args.namespace, sorted(buckets))
        return 1
    source_bucket = next(iter(buckets))
    minio_cfg = load_minio_config(env)
    default_bucket = str(minio_cfg["bucket"]) if args.namespace == "minio" else source_bucket
    if args.namespace == "minio" and not args.target_bucket and source_bucket != default_bucket:
        LOG.error("Main namespace backup index bucket %r does not match configured MinIO bucket %r", source_bucket, default_bucket)
        return 1
    target_bucket = args.target_bucket or default_bucket

    with tempfile.TemporaryDirectory(prefix="hsoj-minio-restore-") as tmpdir:
        tmp = Path(tmpdir)
        db_zst = tmp / "manifest.db.zst"
        db_path = tmp / "manifest.db"
        primary_client, _ = download_manifest_with_failover(available, db_zst)
        subprocess.run(["zstd", "-dc", str(db_zst), "-o", str(db_path)], check=True)

        conn = sqlite3.connect(str(db_path))
        has_pack_uploads = (
            conn.execute(
                "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='pack_uploads'"
            ).fetchone()[0]
            > 0
        )
        client_by_base = {c.base_path: c for c, _ in available}

        pack_candidates: Dict[str, List[Tuple[AlistClient, str, Optional[str]]]] = defaultdict(list)
        if has_pack_uploads:
            for pack_id, target_base, remote_path, sha in conn.execute(
                "SELECT pack_id, target_base_path, remote_path, sha256 FROM pack_uploads"
            ).fetchall():
                norm_base = normalize_remote_path(str(target_base))
                c = client_by_base.get(norm_base)
                if c is not None:
                    pack_candidates[str(pack_id)].append((c, str(remote_path), str(sha)))

        # Order primary_client first, and fall back to packs table if pack_uploads has no matching entry
        for row in conn.execute("SELECT pack_id, remote_path, sha256 FROM packs").fetchall():
            pack_id, remote_path, sha = str(row[0]), str(row[1]), str(row[2])
            ordered = sorted(
                pack_candidates.get(pack_id, []),
                key=lambda item: (0 if item[0].base_path == primary_client.base_path else 1, item[0].base_path),
            )
            if not ordered:
                ordered = [(primary_client, remote_path, sha)]
            pack_candidates[pack_id] = ordered

        if args.prefix:
            rows = conn.execute(
                "SELECT key, size, content_type, pack_id FROM objects WHERE deleted_at IS NULL AND key LIKE ? ORDER BY key",
                (f"{args.prefix}%",),
            ).fetchall()
        else:
            rows = conn.execute(
                "SELECT key, size, content_type, pack_id FROM objects WHERE deleted_at IS NULL ORDER BY key"
            ).fetchall()
        conn.close()

        s3 = create_s3_client(minio_cfg)
        ensure_bucket(s3, target_bucket)
        existing = list_existing_objects(s3, target_bucket)

        by_pack: Dict[str, Dict[str, tuple[int, str]]] = defaultdict(dict)
        skipped = 0
        for key, size, content_type, pack_id in rows:
            if existing.get(key) == int(size):
                skipped += 1
                continue
            by_pack[pack_id][key] = (int(size), str(content_type or "application/octet-stream"))

        need_count = sum(len(v) for v in by_pack.values())
        LOG.info(
            "Restore plan for bucket '%s': total_live=%d, already_present=%d, to_restore=%d objects across %d pack(s).",
            target_bucket,
            len(rows),
            skipped,
            need_count,
            len(by_pack),
        )
        if args.dry_run or need_count == 0:
            return 0

        if not args.yes:
            reply = input(f"Restore {need_count} object(s) into bucket '{target_bucket}'? Type YES to continue: ")
            if reply.strip() != "YES":
                LOG.info("Aborted by user.")
                return 1

        restored = 0
        for pack_idx, (pack_id, obj_map) in enumerate(sorted(by_pack.items()), 1):
            candidates = pack_candidates.get(pack_id)
            if not candidates:
                raise RuntimeError(f"No Alist source recorded for pack {pack_id}")
            pack_zst = tmp / f"{pack_id}.tar.zst"
            pack_tar = tmp / f"{pack_id}.tar"
            download_pack_with_failover(candidates, pack_zst, f"{pack_id} ({pack_idx}/{len(by_pack)})")
            subprocess.run(["zstd", "-dc", str(pack_zst), "-o", str(pack_tar)], check=True)
            pack_zst.unlink(missing_ok=True)

            wanted_arcnames = {f"objects/{k.lstrip('/')}": (k, meta) for k, meta in obj_map.items()}
            with tarfile.open(pack_tar, "r") as tf:
                object_metadata: Dict[str, Dict[str, Any]] = {}
                metadata_member = tf.extractfile("metadata.jsonl")
                if metadata_member is not None:
                    for line in metadata_member:
                        entry = json.loads(line)
                        object_metadata[str(entry.get("key") or "")] = entry
                for member in tf:
                    if not member.isfile() or member.name not in wanted_arcnames:
                        continue
                    key, (_size, content_type) = wanted_arcnames[member.name]
                    fh = tf.extractfile(member)
                    if fh is None:
                        continue
                    try:
                        with tempfile.NamedTemporaryFile(prefix="hsoj-restore-object-") as obj_file:
                            digest = hashlib.sha256()
                            while chunk := fh.read(1024 * 1024):
                                digest.update(chunk)
                                obj_file.write(chunk)
                            obj_file.flush()
                            entry = object_metadata.get(key)
                            if entry:
                                if digest.hexdigest() != entry.get("sha256"):
                                    raise RuntimeError(f"SHA256 mismatch for restored object {key}")
                                metadata = entry.get("user_metadata") or {}
                            else:
                                metadata = {}
                            obj_file.seek(0)
                            extra_args = {"ContentType": content_type}
                            if metadata:
                                extra_args["Metadata"] = metadata
                            s3.upload_fileobj(obj_file, target_bucket, key, ExtraArgs=extra_args)
                    finally:
                        fh.close()
                    restored += 1
            pack_tar.unlink(missing_ok=True)

        LOG.info("MinIO restore completed: restored=%d, skipped_existing=%d", restored, skipped)
        return 0


if __name__ == "__main__":
    raise SystemExit(main())
