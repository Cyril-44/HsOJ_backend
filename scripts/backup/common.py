#!/usr/bin/env python3
"""Shared configuration, hashing, locking, and logging helpers for HsOJ backup scripts."""

from __future__ import annotations

import contextlib
import datetime as dt
import fcntl
import hashlib
import logging
import os
from pathlib import Path
from typing import Dict, Iterator

import yaml

DEFAULT_ENV_FILE = "/etc/hsoj/backup.env"
DEFAULT_API_CONFIG = "/home/cyril/HsOJ/api/config.yaml"


class LockHeldError(RuntimeError):
    """Raised when another backup instance already holds the flock."""


def setup_logging(name: str, verbose: bool = False) -> logging.Logger:
    level = logging.DEBUG if verbose else logging.INFO
    logging.basicConfig(
        level=level,
        format="%(asctime)s [%(levelname)s] %(name)s: %(message)s",
        datefmt="%Y-%m-%dT%H:%M:%SZ",
    )
    return logging.getLogger(name)


def utc_now() -> dt.datetime:
    return dt.datetime.now(dt.timezone.utc)


def utc_stamp(ts: dt.datetime | None = None) -> str:
    return (ts or utc_now()).strftime("%Y%m%dT%H%M%SZ")


def load_env_file(path: str | Path = DEFAULT_ENV_FILE) -> Dict[str, str]:
    env: Dict[str, str] = {}
    p = Path(path)
    if not p.is_file():
        return env
    for raw_line in p.read_text(encoding="utf-8").splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#"):
            continue
        if line.startswith("export "):
            line = line[7:].strip()
        if "=" not in line:
            continue
        key, val = line.split("=", 1)
        key = key.strip()
        val = val.strip()
        if len(val) >= 2 and (
            (val[0] == '"' and val[-1] == '"')
            or (val[0] == "'" and val[-1] == "'")
        ):
            val = val[1:-1]
        env[key] = val
    return env


def env_get(env: Dict[str, str], key: str, default: str = "") -> str:
    return os.environ.get(key, env.get(key, default)).strip()


def env_bool(env: Dict[str, str], key: str, default: bool = False) -> bool:
    raw = env_get(env, key, "")
    if not raw:
        return default
    return raw.lower() in {"1", "true", "yes", "on"}


def env_int(env: Dict[str, str], key: str, default: int) -> int:
    raw = env_get(env, key, "")
    if not raw:
        return default
    return int(raw)


def sha256_file(path: str | Path, chunk_size: int = 1024 * 1024) -> str:
    digest = hashlib.sha256()
    with open(path, "rb") as fh:
        while True:
            chunk = fh.read(chunk_size)
            if not chunk:
                break
            digest.update(chunk)
    return digest.hexdigest()


@contextlib.contextmanager
def acquire_flock(lock_path: str | Path) -> Iterator[None]:
    p = Path(lock_path)
    p.parent.mkdir(parents=True, exist_ok=True)
    fd = os.open(p, os.O_CREAT | os.O_RDWR, 0o600)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise LockHeldError(f"lock already held: {p}") from exc
        os.ftruncate(fd, 0)
        os.write(fd, f"{os.getpid()}\n".encode("ascii"))
        yield
    finally:
        try:
            fcntl.flock(fd, fcntl.LOCK_UN)
        finally:
            os.close(fd)


def load_minio_config(env: Dict[str, str]) -> Dict[str, object]:
    cfg_path = Path(env_get(env, "MINIO_CONFIG_YAML", DEFAULT_API_CONFIG))
    yaml_minio: Dict[str, object] = {}
    if cfg_path.is_file():
        loaded = yaml.safe_load(cfg_path.read_text(encoding="utf-8")) or {}
        if isinstance(loaded, dict) and isinstance(loaded.get("minio"), dict):
            yaml_minio = loaded["minio"]

    endpoint = env_get(env, "MINIO_ENDPOINT") or str(yaml_minio.get("endpoint") or "localhost:9000")
    bucket = env_get(env, "MINIO_BUCKET") or str(yaml_minio.get("bucket") or "hsoj-files")
    access_key = env_get(env, "MINIO_ACCESS_KEY") or str(yaml_minio.get("access_key") or "")
    secret_key = env_get(env, "MINIO_SECRET_KEY") or str(yaml_minio.get("secret_key") or "")
    if env_get(env, "MINIO_USE_SSL"):
        use_ssl = env_bool(env, "MINIO_USE_SSL", False)
    else:
        use_ssl = bool(yaml_minio.get("use_ssl", False))

    scheme = "https" if use_ssl else "http"
    endpoint_url = endpoint if "://" in endpoint else f"{scheme}://{endpoint}"
    return {
        "endpoint_url": endpoint_url,
        "bucket": bucket,
        "access_key": access_key,
        "secret_key": secret_key,
        "use_ssl": use_ssl,
    }
