#!/usr/bin/env python3
"""Pure HTTP REST API client for Alist (not S3/OSS), supporting multi-folder DR."""

from __future__ import annotations

import json
import logging
import os
import posixpath
import re
import tempfile
import time
import urllib.parse
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Dict, Iterable, List, Optional

import requests

from common import env_bool, env_get, sha256_file

LOG = logging.getLogger("alist_client")


class AlistError(RuntimeError):
    """Raised when an Alist API request fails."""


def normalize_remote_path(path: str) -> str:
    stripped = path.strip().strip("/")
    if not stripped:
        return "/"
    cleaned = posixpath.normpath("/" + stripped)
    if cleaned.startswith("//"):
        cleaned = "/" + cleaned.lstrip("/")
    return cleaned


def join_remote_path(*parts: str) -> str:
    joined = "/".join(p.strip("/") for p in parts if p and p.strip("/"))
    return normalize_remote_path("/" + joined) if joined else "/"


def parse_base_paths(env: Dict[str, str], override_path: str = "") -> List[str]:
    if override_path.strip():
        return [normalize_remote_path(override_path)]
    raw_multi = env_get(env, "ALIST_BASE_PATHS")
    if raw_multi:
        raw_parts = re.split(r"[,;\n]+", raw_multi)
    else:
        raw_parts = [env_get(env, "ALIST_BASE_PATH", "/hsoj-backup")]

    result: List[str] = []
    seen = set()
    for part in raw_parts:
        p = part.strip()
        if not p:
            continue
        norm = normalize_remote_path(p)
        if norm not in seen:
            seen.add(norm)
            result.append(norm)
    return result or ["/hsoj-backup"]


@dataclass
class _SharedAuthState:
    token: str = ""


class AlistClient:
    def __init__(
        self,
        base_url: str,
        *,
        token: str = "",
        username: str = "",
        password: str = "",
        base_path: str = "/hsoj-backup",
        as_task: bool = False,
        timeout: int = 300,
        _shared_auth: Optional[_SharedAuthState] = None,
        _shared_session: Optional[requests.Session] = None,
    ) -> None:
        self.base_url = base_url.strip().rstrip("/")
        self.static_token = token.strip()
        self.username = username.strip()
        self.password = password
        self.base_path = normalize_remote_path(base_path or "/hsoj-backup")
        self.as_task = as_task
        self.timeout = timeout
        self._auth = _shared_auth if _shared_auth is not None else _SharedAuthState(token=self.static_token)
        if self.static_token and not self._auth.token:
            self._auth.token = self.static_token
        self._session = _shared_session if _shared_session is not None else requests.Session()

    @property
    def _token(self) -> str:
        return self._auth.token

    @_token.setter
    def _token(self, value: str) -> None:
        self._auth.token = value

    @classmethod
    def from_env(cls, env: Dict[str, str], *, override_path: str = "") -> "AlistClient":
        paths = parse_base_paths(env, override_path=override_path)
        return cls.from_env_all(env, override_path=paths[0])[0]

    @classmethod
    def from_env_all(cls, env: Dict[str, str], *, override_path: str = "") -> List["AlistClient"]:
        paths = parse_base_paths(env, override_path=override_path)
        base_url = env_get(env, "ALIST_URL")
        token = env_get(env, "ALIST_TOKEN")
        username = env_get(env, "ALIST_USERNAME")
        password = env_get(env, "ALIST_PASSWORD")
        as_task = env_bool(env, "ALIST_AS_TASK", False)
        timeout = int(env_get(env, "ALIST_TIMEOUT_SECONDS", "1800") or "1800")
        shared_auth = _SharedAuthState(token=token.strip())
        shared_session = requests.Session()
        return [
            cls(
                base_url=base_url,
                token=token,
                username=username,
                password=password,
                base_path=p,
                as_task=as_task,
                timeout=timeout,
                _shared_auth=shared_auth,
                _shared_session=shared_session,
            )
            for p in paths
        ]

    def is_configured(self) -> bool:
        if not self.base_url or "example" in self.base_url.lower():
            return False
        if self.static_token and not self.static_token.startswith("<"):
            return True
        if self.username and self.password and not self.password.startswith("<"):
            return True
        return False

    def remote(self, *parts: str) -> str:
        return join_remote_path(self.base_path, *parts)

    def _ensure_token(self, force_refresh: bool = False) -> str:
        if self.static_token and not force_refresh:
            self._token = self.static_token
            return self._token
        if self._token and not force_refresh:
            return self._token
        if not (self.username and self.password):
            if self.static_token:
                return self.static_token
            raise AlistError("Alist authentication is not configured (need ALIST_TOKEN or ALIST_USERNAME + ALIST_PASSWORD)")
        resp = self._session.post(
            f"{self.base_url}/api/auth/login",
            json={"username": self.username, "password": self.password},
            timeout=30,
        )
        resp.raise_for_status()
        payload = resp.json()
        if payload.get("code") != 200 or not (payload.get("data") or {}).get("token"):
            raise AlistError(f"Alist login failed: code={payload.get('code')} message={payload.get('message')}")
        self._token = str(payload["data"]["token"])
        return self._token

    def _api_post(self, endpoint: str, body: Dict[str, Any], *, allow_codes: tuple[int, ...] = ()) -> Dict[str, Any]:
        for attempt in range(2):
            token = self._ensure_token(force_refresh=(attempt == 1))
            resp = self._session.post(
                f"{self.base_url}{endpoint}",
                headers={"Authorization": token, "Content-Type": "application/json"},
                json=body,
                timeout=60,
            )
            if resp.status_code == 401 and attempt == 0 and self.username and self.password:
                continue
            resp.raise_for_status()
            payload = resp.json()
            code = payload.get("code")
            if code == 401 and attempt == 0 and self.username and self.password:
                continue
            if code == 200 or code in allow_codes:
                return payload
            raise AlistError(f"Alist POST {endpoint} failed: code={code} message={payload.get('message')}")
        raise AlistError(f"Alist POST {endpoint} unauthorized after re-login")

    def mkdir_p(self, remote_dir: str) -> None:
        norm = normalize_remote_path(remote_dir)
        if norm == "/":
            return
        parts = [p for p in norm.split("/") if p]
        cur = ""
        for part in parts:
            cur = f"{cur}/{part}"
            if self.get_meta(cur) is not None:
                continue
            resp_payload = self._api_post("/api/fs/mkdir", {"path": cur}, allow_codes=(400, 500))
            code = resp_payload.get("code")
            msg = str(resp_payload.get("message") or "").lower()
            if code == 200 or "exist" in msg:
                continue
            raise AlistError(f"Alist mkdir {cur} failed: code={code} message={resp_payload.get('message')}")

    def get_meta(self, remote_path: str) -> Optional[Dict[str, Any]]:
        norm = normalize_remote_path(remote_path)
        payload = self._api_post("/api/fs/get", {"path": norm, "password": ""}, allow_codes=(404, 500))
        code = payload.get("code")
        if code == 200:
            return payload.get("data")
        msg = str(payload.get("message") or "").lower()
        if code in (404, 500) and (
            "not found" in msg
            or "no such" in msg
            or "failed get" in msg
            or "object not found" in msg
            or "does not exist" in msg
        ):
            return None
        if code == 404:
            return None
        raise AlistError(f"Alist get {norm} failed: code={code} message={payload.get('message')}")

    def list_dir(self, remote_dir: str, *, refresh: bool = True) -> List[Dict[str, Any]]:
        norm = normalize_remote_path(remote_dir)
        items: List[Dict[str, Any]] = []
        page = 1
        per_page = 100
        while True:
            payload = self._api_post(
                "/api/fs/list",
                {
                    "path": norm,
                    "password": "",
                    "page": page,
                    "per_page": per_page,
                    "refresh": refresh if page == 1 else False,
                },
                allow_codes=(404, 500),
            )
            code = payload.get("code")
            if code != 200:
                msg = str(payload.get("message") or "").lower()
                if code == 404 or "not found" in msg or "no such" in msg or "does not exist" in msg:
                    return []
                raise AlistError(f"Alist list {norm} failed: code={code} message={payload.get('message')}")
            data = payload.get("data") or {}
            content = data.get("content") or []
            items.extend(content)
            total = int(data.get("total") or len(items))
            if not content or len(items) >= total or len(content) < per_page:
                break
            page += 1
        return items

    def put_file(
        self,
        local_path: str | Path,
        remote_path: str,
        *,
        as_task: Optional[bool] = None,
        retries: int = 3,
    ) -> Dict[str, Any]:
        p = Path(local_path)
        size = p.stat().st_size
        norm = normalize_remote_path(remote_path)
        parent = posixpath.dirname(norm)
        self.mkdir_p(parent)
        use_task = self.as_task if as_task is None else as_task
        encoded_path = urllib.parse.quote(norm, safe="/")

        last_err: Optional[Exception] = None
        for attempt in range(1, retries + 1):
            try:
                token = self._ensure_token(force_refresh=(attempt > 1 and bool(self.username and self.password)))
                headers = {
                    "Authorization": token,
                    "File-Path": encoded_path,
                    "Content-Length": str(size),
                    "Content-Type": "application/octet-stream",
                    "As-Task": "true" if use_task else "false",
                }
                with open(p, "rb") as fh:
                    resp = self._session.put(
                        f"{self.base_url}/api/fs/put",
                        headers=headers,
                        data=fh,
                        timeout=self.timeout,
                    )
                if resp.status_code == 401 and self.username and self.password:
                    self._ensure_token(force_refresh=True)
                    raise AlistError("Alist PUT 401 unauthorized; retrying after re-login")
                resp.raise_for_status()
                payload = resp.json()
                if payload.get("code") == 401 and self.username and self.password:
                    self._ensure_token(force_refresh=True)
                    raise AlistError("Alist PUT code=401; retrying after re-login")
                if payload.get("code") != 200:
                    raise AlistError(f"Alist PUT {norm} failed: code={payload.get('code')} message={payload.get('message')}")
                meta = self._verify_uploaded_size(norm, size, wait_for_task=use_task)
                return meta
            except Exception as exc:  # noqa: BLE001
                last_err = exc
                if attempt < retries:
                    delay = min(15, 2 ** attempt)
                    LOG.warning("Upload retry %d/%d for %s after error: %s", attempt, retries, norm, exc)
                    time.sleep(delay)
        raise AlistError(f"Failed to upload {norm} after {retries} attempts: {last_err}") from last_err

    def _verify_uploaded_size(self, remote_path: str, expected_size: int, *, wait_for_task: bool) -> Dict[str, Any]:
        deadline = time.monotonic() + (120.0 if wait_for_task else 30.0)
        parent_dir = posixpath.dirname(remote_path)
        file_name = posixpath.basename(remote_path)
        refreshed = False
        while True:
            meta = self.get_meta(remote_path)
            if meta is None:
                # Alist drivers (e.g. GoogleDrive) can return stale cache on /api/fs/get right after PUT;
                # force-refresh the parent directory listing before concluding the file is missing.
                entries = self.list_dir(parent_dir, refresh=True)
                refreshed = True
                match = next((e for e in entries if e.get("name") == file_name), None)
                if match is not None and int(match.get("size", -1)) == expected_size:
                    meta = self.get_meta(remote_path) or match
            if meta is not None:
                remote_size = int(meta.get("size", -1))
                if remote_size == expected_size:
                    return meta
                if not refreshed:
                    self.list_dir(parent_dir, refresh=True)
                    refreshed = True
                if wait_for_task and remote_size >= 0 and time.monotonic() >= deadline:
                    raise AlistError(
                        f"Uploaded size mismatch on Alist for {remote_path}: local={expected_size}, remote={remote_size}"
                    )
            if time.monotonic() >= deadline:
                raise AlistError(f"Uploaded file missing or size mismatch on Alist for {remote_path}")
            time.sleep(2.0)

    def put_bytes(self, data: bytes, remote_path: str) -> Dict[str, Any]:
        with tempfile.NamedTemporaryFile(prefix="hsoj-alist-", delete=False) as tf:
            tmp_path = Path(tf.name)
            tf.write(data)
        try:
            return self.put_file(tmp_path, remote_path, as_task=False)
        finally:
            tmp_path.unlink(missing_ok=True)

    def put_json(self, obj: Any, remote_path: str) -> Dict[str, Any]:
        raw = json.dumps(obj, ensure_ascii=False, indent=2, sort_keys=True).encode("utf-8")
        return self.put_bytes(raw, remote_path)

    def download_file(
        self,
        remote_path: str,
        local_path: str | Path,
        *,
        expected_sha256: Optional[str] = None,
    ) -> Path:
        norm = normalize_remote_path(remote_path)
        meta = self.get_meta(norm)
        if not meta:
            raise AlistError(f"Remote file not found on Alist: {norm}")
        raw_url = str(meta.get("raw_url") or "")
        if not raw_url:
            raw_url = f"{self.base_url}/d{urllib.parse.quote(norm, safe='/')}"
        elif raw_url.startswith("/"):
            raw_url = f"{self.base_url}{raw_url}"

        base_host = urllib.parse.urlsplit(self.base_url).netloc
        target_host = urllib.parse.urlsplit(raw_url).netloc
        headers: Dict[str, str] = {}
        if base_host == target_host:
            headers["Authorization"] = self._ensure_token()

        dst = Path(local_path)
        dst.parent.mkdir(parents=True, exist_ok=True)
        tmp = dst.with_name(f".{dst.name}.part.{os.getpid()}")
        try:
            with self._session.get(raw_url, headers=headers, stream=True, timeout=self.timeout, allow_redirects=True) as resp:
                resp.raise_for_status()
                with open(tmp, "wb") as out:
                    for chunk in resp.iter_content(chunk_size=1024 * 1024):
                        if chunk:
                            out.write(chunk)
            if expected_sha256:
                actual = sha256_file(tmp)
                if actual.lower() != expected_sha256.lower():
                    raise AlistError(
                        f"SHA-256 mismatch for {norm}: expected={expected_sha256}, actual={actual}"
                    )
            os.replace(tmp, dst)
            return dst
        except Exception:
            tmp.unlink(missing_ok=True)
            raise

    def download_json(self, remote_path: str, default: Any = None) -> Any:
        norm = normalize_remote_path(remote_path)
        if self.get_meta(norm) is None:
            return default
        with tempfile.NamedTemporaryFile(prefix="hsoj-alist-json-", delete=False) as tf:
            tmp = Path(tf.name)
        try:
            self.download_file(norm, tmp)
            return json.loads(tmp.read_text(encoding="utf-8"))
        finally:
            tmp.unlink(missing_ok=True)

    def remove(self, remote_dir: str, names: Iterable[str]) -> None:
        name_list = [n for n in names if n]
        if not name_list:
            return
        norm_dir = normalize_remote_path(remote_dir)
        payload = self._api_post(
            "/api/fs/remove",
            {"dir": norm_dir, "names": name_list},
            allow_codes=(404,),
        )
        code = payload.get("code")
        if code not in (200, 404):
            raise AlistError(f"Alist remove {norm_dir} {name_list} failed: code={code} message={payload.get('message')}")
