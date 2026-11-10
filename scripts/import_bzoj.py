#!/usr/bin/env python3
"""Import a prepared BZOJ manifest through the private HsOJ API.

The source conversion is intentionally separate. This command consumes its
JSONL output and never fetches or interprets source HTML itself.
"""

import argparse
import hashlib
import json
import mimetypes
import tempfile
import os
import re
import stat
import sys
import uuid
import threading
import subprocess
from concurrent.futures import FIRST_COMPLETED, ThreadPoolExecutor, wait
from pathlib import Path, PurePosixPath
from urllib.parse import urlsplit
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

try:
    import requests
except ImportError:  # pragma: no cover - reported when invoked
    requests = None

try:
    import boto3
    from botocore.config import Config
except ImportError:  # pragma: no cover - reported when invoked
    boto3 = None
    Config = None


MIN_ID, MAX_ID = 1000, 5999
MAX_FILE = 200 * 1024 * 1024
MAX_FILES = 500
UPLOAD_CHUNK_BYTES = 32 * 1024 * 1024
ROOT_DOMAIN = "00000000-0000-0000-0000-000000000000"
LARGE_UPLOAD_LOCK = threading.Lock()


class ImportErrorSafe(RuntimeError):
    """An actionable import error that contains no secret material."""

    def __init__(self, message, status_code=None):
        super().__init__(message)
        self.status_code = status_code


def read_private_file(path, label):
    path = Path(path)
    try:
        mode = stat.S_IMODE(path.stat().st_mode)
        data = path.read_text(encoding="utf-8")
    except OSError as exc:
        raise ImportErrorSafe(f"cannot read {label}: {exc.strerror}") from None
    if mode & 0o077:
        raise ImportErrorSafe(f"{label} must have mode 0600 (or stricter)")
    return data


def read_token(path):
    token = read_private_file(path, "API token file").strip()
    if not token or "\n" in token or "\r" in token:
        raise ImportErrorSafe("API token file must contain one non-empty token")
    return token


def parse_source_secret(path):
    """Read a mode-0600 JSON file with access_key_id/secret_access_key."""
    raw = read_private_file(path, "source secret file")
    try:
        values = json.loads(raw)
    except ValueError:
        raise ImportErrorSafe("source secret file must be valid JSON") from None
    if not isinstance(values, dict):
        raise ImportErrorSafe("source secret file must contain a JSON object")
    access = values.get("access_key_id")
    secret = values.get("secret_access_key")
    if not isinstance(access, str) or not access or not isinstance(secret, str) or not secret:
        raise ImportErrorSafe("source secret file is missing access_key_id or secret_access_key")
    return access, secret


def validate_base(base):
    parsed = urlsplit(base)
    if parsed.scheme not in ("http", "https") or not parsed.hostname:
        raise ImportErrorSafe("--base must be an HTTP(S) URL on loopback")
    host = parsed.hostname.lower().rstrip(".")
    if host not in ("localhost", "127.0.0.1", "::1"):
        raise ImportErrorSafe("--base must use localhost, 127.0.0.1, or ::1")
    if parsed.username or parsed.password or parsed.query or parsed.fragment:
        raise ImportErrorSafe("--base cannot contain credentials, query, or fragment")
    return base.rstrip("/")


class ApiClient:
    def __init__(self, base, token):
        if requests is None:
            raise ImportErrorSafe("the requests package is required")
        self.base = validate_base(base)
        self.session = requests.Session()
        self.session.trust_env = False
        self.session.headers.update({"Authorization": f"Bearer {token}",
                                     "Accept": "application/json"})

    def request(self, method, path, *, payload=None, headers=None, files=None, timeout=180):
        try:
            response = self.session.request(method, self.base + path, json=payload,
                                            headers=headers, files=files, timeout=timeout)
        except requests.RequestException as exc:
            # Avoid echoing request headers and URL credentials into logs.
            raise ImportErrorSafe(f"API request failed ({method} {path}): {type(exc).__name__}") from None
        if not response.ok:
            code = ""
            message = f"HTTP {response.status_code}"
            try:
                err = response.json().get("error", {})
                code = err.get("code", "")
                message = err.get("message", message)
            except (ValueError, AttributeError):
                pass
            raise ImportErrorSafe(f"API {method} {path} failed: {message[:240]}" +
                                  (f" [{code}]" if code else ""), status_code=response.status_code)
        if not response.content:
            return {}
        try:
            return response.json()
        except ValueError:
            raise ImportErrorSafe(f"API {method} {path} returned invalid JSON") from None

    def data(self, method, path, **kwargs):
        result = self.request(method, path, **kwargs)
        if result.get("error"):
            raise ImportErrorSafe(f"API {method} {path} returned an error")
        return result.get("data", {})

    def get_editor(self, slug):
        return self.data("GET", f"/problems/{slug}/editor")

    def get_files(self, slug):
        return self.data("GET", f"/problems/{slug}/files")

    def verify_download_hash(self, file_id, expected_hash, expected_size):
        try:
            response = self.session.get(self.base + f"/files/{file_id}/raw", stream=True, timeout=180)
            if not response.ok:
                raise ImportErrorSafe(f"existing asset cannot be verified (HTTP {response.status_code})",
                                      status_code=response.status_code)
            digest, size = hashlib.sha256(), 0
            for chunk in response.iter_content(1024 * 1024):
                if chunk:
                    size += len(chunk)
                    digest.update(chunk)
            response.close()
        except requests.RequestException as exc:
            raise ImportErrorSafe(f"asset verification failed ({type(exc).__name__})") from None
        if size != expected_size or digest.hexdigest() != expected_hash.lower():
            raise ImportErrorSafe("existing statement asset checksum mismatch")

    def upload_batch(self, slug, paths, files):
        editor = self.get_editor(slug)
        version = editor["version"]
        body = [("operationId", (None, str(uuid.uuid4())))]
        handles = []
        try:
            last_dir = object()
            for relative, path in zip(paths, files):
                directory = str(PurePosixPath(relative).parent)
                if directory == ".":
                    directory = ""
                if directory != last_dir:
                    body.append(("path", (None, directory)))
                    last_dir = directory
                handle = open(path, "rb")
                handles.append(handle)
                body.append(("file", (PurePosixPath(relative).name, handle,
                                       mimetypes.guess_type(relative)[0] or "application/octet-stream")))
            return self.data("POST", f"/problems/{slug}/files", files=body,
                             headers={"If-Match": f'"{version}"'}, timeout=900)
        finally:
            for handle in handles:
                handle.close()

    def create_asset(self, slug, name, path, content_type):
        with open(path, "rb") as source:
            result = self.data("POST", "/files/upload", files={
                "category": (None, "assets"),
                "name": (None, name), "contentType": (None, content_type),
                "file": (name, source, content_type),
            }, timeout=900)
        return result


def source_client(endpoint, bucket, secret_file=None):
    if boto3 is None:
        raise ImportErrorSafe("boto3 is required to read source testcase objects")
    access = os.environ.get("BZOJ_SOURCE_ACCESS_KEY_ID")
    secret = os.environ.get("BZOJ_SOURCE_SECRET_ACCESS_KEY")
    if secret_file:
        access, secret = parse_source_secret(secret_file)
    if not access or not secret:
        raise ImportErrorSafe("set BZOJ_SOURCE_ACCESS_KEY_ID and BZOJ_SOURCE_SECRET_ACCESS_KEY or use --source-secret-file")
    if not endpoint or not bucket:
        raise ImportErrorSafe("--source-endpoint and --source-bucket are required")
    parsed = urlsplit(endpoint)
    if parsed.scheme not in ("http", "https") or not parsed.hostname or parsed.username or parsed.password or parsed.query or parsed.fragment:
        raise ImportErrorSafe("--source-endpoint must be an HTTP(S) endpoint without credentials, query, or fragment")
    client = boto3.client("s3", endpoint_url=endpoint,
                          aws_access_key_id=access, aws_secret_access_key=secret,
                          config=Config(signature_version="s3v4", s3={"addressing_style": "path"}, proxies={}))
    return client, bucket


def load_manifest(path):
    records = []
    try:
        with open(path, encoding="utf-8") as stream:
            for line_no, line in enumerate(stream, 1):
                if not line.strip():
                    continue
                try:
                    item = json.loads(line)
                except ValueError as exc:
                    raise ImportErrorSafe(f"manifest line {line_no}: invalid JSON ({exc.msg})") from None
                if not isinstance(item, dict):
                    raise ImportErrorSafe(f"manifest line {line_no}: expected a JSON object")
                item["_line"] = line_no
                records.append(item)
    except OSError as exc:
        raise ImportErrorSafe(f"cannot read manifest: {exc.strerror}") from None
    return records


def validate_manifest(records, only=None, limit=0):
    """Structural validation shared by read-only preflight and apply."""
    errors, ids = [], set()
    selected = []
    for record in records:
        line = record["_line"]
        display_id = record.get("displayId")
        if not isinstance(display_id, int) or isinstance(display_id, bool) or not MIN_ID <= display_id <= MAX_ID:
            errors.append(f"line {line}: displayId must be an integer from {MIN_ID} to {MAX_ID}")
            continue
        if display_id in ids:
            errors.append(f"line {line}: duplicate displayId {display_id}")
        ids.add(display_id)
        if only and display_id not in only:
            continue
        selected.append(record)
    if only:
        found = {r.get("displayId") for r in records}
        for display_id in sorted(only - found):
            errors.append(f"--only requested missing displayId {display_id}")
    if limit:
        selected = selected[:limit]
    return selected, errors


def file_sha256(path):
    digest = hashlib.sha256()
    with open(path, "rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def normalize_relative_path(value, label):
    if not isinstance(value, str) or not value or "\\" in value or "\x00" in value:
        raise ImportErrorSafe(f"{label} must be a non-empty relative POSIX path")
    path = PurePosixPath(value)
    if path.is_absolute() or any(part in ("", ".", "..") for part in value.split("/")):
        raise ImportErrorSafe(f"{label} contains an unsafe path")
    return path.as_posix()


def validate_record(record):
    line = record["_line"]
    required = {"source": "bzojch", "typeCode": "traditional"}
    for key, expected in required.items():
        if record.get(key) != expected:
            raise ImportErrorSafe(f"line {line}: {key} must be {expected!r}")
    for key in ("title", "bodyHtml"):
        if not isinstance(record.get(key), str) or not record[key].strip():
            raise ImportErrorSafe(f"line {line}: {key} must be non-empty text")
    for key in ("testFiles", "statementAttachments", "samples", "limitations"):
        if not isinstance(record.get(key), list):
            raise ImportErrorSafe(f"line {line}: {key} must be an array")
    if not isinstance(record.get("typeConfig"), (dict, type(None))):
        raise ImportErrorSafe(f"line {line}: typeConfig must be an object or null")
    if not isinstance(record.get("testGroups"), list):
        raise ImportErrorSafe(f"line {line}: testGroups must be an array")
    if record["limitations"]:
        raise ImportErrorSafe(f"displayId {record.get('displayId')}: source limitations remain and prevent faithful judging")
    names, total = set(), 0
    for item in record["testFiles"]:
        if not isinstance(item, dict):
            raise ImportErrorSafe(f"line {line}: malformed test file entry")
        path = normalize_relative_path(item.get("path"), "test file path")
        if path in names:
            raise ImportErrorSafe(f"line {line}: duplicate test file path {path}")
        names.add(path)
        if not re.fullmatch(r"[0-9a-fA-F-]{36}", str(item.get("uuid", ""))):
            raise ImportErrorSafe(f"line {line}: invalid source UUID for {path}")
        size = item.get("size")
        if not isinstance(size, int) or isinstance(size, bool) or size < 0 or size > MAX_FILE:
            raise ImportErrorSafe(f"line {line}: invalid file size for {path}")
        total += size
    for item in record["statementAttachments"]:
        if not isinstance(item, dict):
            raise ImportErrorSafe(f"line {line}: malformed statement attachment")
        normalize_relative_path(item.get("sourcePath"), "statement attachment sourcePath")
        if not isinstance(item.get("filename"), str) or not item["filename"]:
            raise ImportErrorSafe(f"line {line}: invalid statement attachment filename")
        if not isinstance(item.get("size"), int) or not isinstance(item.get("sha256"), str):
            raise ImportErrorSafe(f"line {line}: statement attachment needs size and sha256")
        if PurePosixPath(item["filename"]).name != item["filename"] or item["filename"] in (".", ".."):
            raise ImportErrorSafe(f"line {line}: unsafe statement attachment filename")
    config = record.get("typeConfig") or {}
    comparison = config.get("comparison") if isinstance(config, dict) else None
    comparison_type = comparison.get("type") if isinstance(comparison, dict) else None
    if comparison_type == "custom" and not record.get("checkerPath"):
        raise ImportErrorSafe(f"displayId {record.get('displayId')}: custom checker source is missing")
    if record.get("checkerPath") and record.get("checkerPath") not in {x["path"] for x in record["testFiles"]}:
        raise ImportErrorSafe(f"displayId {record.get('displayId')}: checkerPath is not in testFiles")
    for sample in record["samples"]:
        if not isinstance(sample, dict) or "inputData" not in sample or "outputData" not in sample:
            raise ImportErrorSafe(f"line {line}: malformed statement sample")
    for group in record["testGroups"]:
        if not isinstance(group, dict) or not isinstance(group.get("cases"), list):
            raise ImportErrorSafe(f"line {line}: malformed testGroups entry")
        for case in group["cases"]:
            if not isinstance(case, dict):
                raise ImportErrorSafe(f"line {line}: malformed testcase pair")
            for key in ("inputPath", "outputPath"):
                normalize_relative_path(case.get(key), f"testGroups.{key}")
    return total


def testcase_pairs(record):
    """Resolve preparer's explicit, original testcase ordering and paths."""
    by_path = {normalize_relative_path(item["path"], "test file path"): item
               for item in record["testFiles"]}
    groups = record["testGroups"]
    if not groups:
        expected = {p for p in by_path if p != record.get("checkerPath")}
        if expected:
            raise ImportErrorSafe(f"displayId {record['displayId']}: test files exist but testcase ordering is absent")
        return []
    if len(groups) != 1:
        raise ImportErrorSafe(f"displayId {record['displayId']}: expected one source testcase group")
    pairs = []
    seen = set()
    for case in groups[0]["cases"]:
        ip = normalize_relative_path(case["inputPath"], "test input path")
        op = normalize_relative_path(case["outputPath"], "test output path")
        if ip not in by_path or op not in by_path:
            raise ImportErrorSafe(f"displayId {record['displayId']}: testcase references missing file")
        if ip == record.get("checkerPath") or op == record.get("checkerPath"):
            raise ImportErrorSafe(f"displayId {record['displayId']}: checker cannot be testcase data")
        if ip in seen or op in seen or PurePosixPath(ip).suffix.lower() != ".in" or PurePosixPath(op).suffix.lower() != ".out":
            raise ImportErrorSafe(f"displayId {record['displayId']}: invalid or reused testcase paths")
        seen.update((ip, op))
        pairs.append((ip[:-3], by_path[ip], by_path[op]))
    expected = {p for p in by_path if p != record.get("checkerPath")}
    if seen != expected:
        raise ImportErrorSafe(f"displayId {record['displayId']}: unmatched or unreferenced testcase files")
    return pairs


def download_source_object(s3, bucket, item, target):
    key = str(item["uuid"])
    try:
        response = s3.get_object(Bucket=bucket, Key=key)
        try:
            expected = response.get("ContentLength")
            if expected != item["size"]:
                raise ImportErrorSafe(f"source object size mismatch for {item['path']}")
            written = 0
            with open(target, "wb") as output:
                while True:
                    chunk = response["Body"].read(1024 * 1024)
                    if not chunk:
                        break
                    written += len(chunk)
                    if written > item["size"]:
                        raise ImportErrorSafe(f"source object exceeds expected size for {item['path']}")
                    output.write(chunk)
            if written != item["size"]:
                raise ImportErrorSafe(f"source object size mismatch for {item['path']}")
        finally:
            response["Body"].close()
    except ImportErrorSafe:
        raise
    except Exception as exc:
        raise ImportErrorSafe(f"source object unavailable for {item['path']} ({type(exc).__name__})") from None


def generated_line_checker():
    """BZOJ lines checker behavior encoded in a testlib-compatible checker."""
    return r'''#include "testlib.h"
#include <algorithm>
#include <fstream>
#include <string>
#include <vector>
static std::string norm(std::string s) {
    while (!s.empty() && (s.back() == ' ' || s.back() == '\f' || s.back() == '\t' ||
           s.back() == '\r' || s.back() == '\v' || s.back() == '\n')) s.pop_back();
    for (char &c : s) if (c >= 'A' && c <= 'Z') c = char(c - 'A' + 'a');
    return s;
}
static bool nextNonEmpty(InStream &f, std::string &line, long long &emptyBefore) {
    emptyBefore = 0;
    while (!f.eof()) {
        std::string raw = f.readLine();
        raw = norm(raw);
        if (raw.empty()) { ++emptyBefore; continue; }
        line = raw;
        return true;
    }
    return false; // trailing blank lines are intentionally ignored
}
int main(int argc, char *argv[]) {
    registerTestlibCmd(argc, argv);
    if (argc < 4) quitf(_fail, "checker requires output and answer files");
    std::string outLine, ansLine; long long outEmpty, ansEmpty;
    while (true) {
        bool hasOut = nextNonEmpty(ouf, outLine, outEmpty);
        bool hasAns = nextNonEmpty(ans, ansLine, ansEmpty);
        if (!hasOut || !hasAns) {
            if (hasOut != hasAns) quitf(_wa, "line count differs");
            break;
        }
        if (outEmpty != ansEmpty || outLine != ansLine) quitf(_wa, "line output differs");
    }
    quitf(_ok, "accepted");
}'''


def html_to_markdown_assets(body, uploaded):
    """Keep canonical HTML layout inert and add authenticated local media links."""
    refs = re.findall(r"(?:src|href)=[\"']\.\./file/([^\"'#]+)", body, re.I)
    appendix = []
    for ref in refs:
        name = Path(ref).name
        file_id = uploaded.get(name)
        if not file_id:
            continue
        display_name = safe_display_name(name)
        suffix = Path(display_name).suffix.lower()
        safe_raster = suffix in (".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp")
        link = f"/files/{file_id}/raw"
        label = display_name.replace("\\", "\\\\").replace("]", "\\]").replace("(", "\\(").replace(")", "\\)")
        appendix.append(f"\n\n![{label}]({link})" if safe_raster else
                        f"\n\n[Original attachment: {label}]({link})")
    inert = re.sub(r"\s+(?:src|href)=[\"']\.\./file/[^\"']+[\"']", "", body, flags=re.I)
    return inert + "".join(appendix)


def build_testdata(pairs, uploaded):
    if not pairs:
        return None
    cases = []
    for _stem, in_file, out_file in pairs:
        cases.append({"type": "traditional", "input": {"fileId": uploaded[in_file["path"]]},
                      "expectedOutput": {"fileId": uploaded[out_file["path"]]}})
    return {"subtaskMode": False, "groups": [{"name": "tests", "ordinal": 1,
            "scoringType": "sum", "score": 100, "cases": cases}]}


def editor_payload(record, editor, uploaded, checker_id):
    pairs = testcase_pairs(record)
    branch = statement_branch(record, uploaded)
    payload = {"expectedRevision": editor["version"],
               "reason": f"BZOJ archive import ({record['displayId']})",
               "typeCode": "traditional", "branches": [branch]}
    if checker_id:
        payload["typeConfig"] = {"checker": {"kind": "testlib", "source": {"fileId": checker_id}}}
    # No source cases means an intentionally statement-only, non-submittable problem.
    if pairs:
        payload["testdata"] = build_testdata(pairs, uploaded)
    else:
        payload["metadata"] = {"languages": []}
    return payload


def load_inventory(path):
    inventory = {}
    if not path:
        return inventory
    try:
        with open(path, encoding="utf-8") as stream:
            for number, line in enumerate(stream, 1):
                if not line.strip():
                    continue
                try:
                    pair = json.loads(line)
                    key, size = pair
                    if not isinstance(key, str) or not isinstance(size, int):
                        raise ValueError
                    inventory[key] = size
                except (ValueError, TypeError):
                    raise ImportErrorSafe(f"inventory line {number}: expected [uuid,size]") from None
    except OSError as exc:
        raise ImportErrorSafe(f"cannot read source inventory: {exc.strerror}") from None
    return inventory


def source_path(source_root, relative):
    relative = normalize_relative_path(relative, "sourcePath")
    root = Path(source_root).resolve()
    candidate = (root / relative).resolve()
    if root not in candidate.parents or not candidate.is_file():
        raise ImportErrorSafe(f"statement attachment is unavailable: {relative}")
    return candidate


def safe_display_name(source_name):
    # Some legacy archive filenames include query-shaped suffixes literally.
    # Keep those exact names for manifest matching, but do not expose them as
    # browser download names or use PHP-like MIME types for opaque bytes.
    name = Path(source_name).name.split("?", 1)[0]
    name = re.sub(r"[\x00-\x1f\x7f\\/:*\"<>|]", "_", name).strip(" .")
    return name[:200] or "attachment"


def preflight_records(records, source_root, inventory):
    errors, skipped_no_data = [], []
    for record in records:
        try:
            validate_record(record)
            pairs = testcase_pairs(record)
            for entry in record["testFiles"]:
                key = str(entry["uuid"])
                if inventory and (key not in inventory or inventory[key] != entry["size"]):
                    raise ImportErrorSafe(f"displayId {record['displayId']}: source inventory mismatch for {entry['path']}")
            for attachment in record["statementAttachments"]:
                path = source_path(source_root, attachment["sourcePath"])
                if path.stat().st_size != attachment["size"] or file_sha256(path) != attachment["sha256"]:
                    raise ImportErrorSafe(f"displayId {record['displayId']}: statement attachment checksum mismatch")
            refs = {Path(ref).name for ref in re.findall(
                r"(?:src|href)=[\"']\.\./file/([^\"'#]+)", record["bodyHtml"], re.I)}
            attachment_names = {entry["filename"] for entry in record["statementAttachments"]}
            if refs - attachment_names:
                raise ImportErrorSafe(f"displayId {record['displayId']}: source HTML references unmatched attachments")
            config = record.get("typeConfig") or {}
            limit = config.get("timeLimitMs") if isinstance(config, dict) else None
            if not isinstance(limit, int) or limit < 0:
                raise ImportErrorSafe(f"displayId {record['displayId']}: invalid source time limit")
            if limit == 0 and record["displayId"] != 1992:
                raise ImportErrorSafe(f"displayId {record['displayId']}: zero source time limit has no approved mapping")
            if not pairs:
                skipped_no_data.append(record["displayId"])
        except ImportErrorSafe as exc:
            errors.append(str(exc))
    return errors, skipped_no_data


def list_items(data):
    if isinstance(data, dict):
        value = data.get("items", [])
        return value if isinstance(value, list) else []
    return data if isinstance(data, list) else []


def ensure_bzoj_bank(client):
    banks = list_items(client.data("GET", "/problem-banks"))
    for bank in banks:
        if bank.get("slug") == "bzoj":
            if bank.get("kind") != "local" or bank.get("adapter") not in (None, "builtin"):
                raise ImportErrorSafe("existing bzoj bank is not a built-in local bank")
            if not bank.get("isEnabled", True):
                raise ImportErrorSafe("existing bzoj bank is disabled")
            return bank["id"]
    result = client.data("POST", "/problem-banks", payload={
        "slug": "bzoj", "displayName": "BZOJ", "kind": "local", "adapter": "builtin", "isEnabled": True
    }, headers={"Idempotency-Key": "bzoj-import-bank-create"})
    return result["id"]


def problem_detail(client, slug):
    try:
        return client.data("GET", f"/problems/{slug}")
    except ImportErrorSafe as exc:
        if exc.status_code == 404:
            return None
        raise


def stream_local_asset(client, slug, name, path, content_type, expected_size=None, expected_hash=None):
    if expected_size is not None and Path(path).stat().st_size != expected_size:
        raise ImportErrorSafe(f"statement attachment size changed: {name}")
    if expected_hash and file_sha256(path) != expected_hash:
        raise ImportErrorSafe(f"statement attachment checksum changed: {name}")
    if Path(path).stat().st_size > UPLOAD_CHUNK_BYTES:
        with LARGE_UPLOAD_LOCK:
            return client.create_asset(slug, name, path, content_type)
    return client.create_asset(slug, name, path, content_type)


def revision_of(editor):
    return editor.get("currentRevision", {}) if isinstance(editor, dict) else {}


def upload_source_assets(client, record, source_root, existing_editor):
    uploaded = {}
    old_statement = "\n".join(str(branch.get("statement", ""))
                                for branch in revision_of(existing_editor).get("branches", []))
    for attachment in record["statementAttachments"]:
        display_name = safe_display_name(attachment["filename"])
        match = re.search(r"(?:\[Original attachment: " + re.escape(display_name) +
                          r"\]|!\[" + re.escape(display_name) +
                          r"\])\(/files/([0-9a-fA-F-]{36})/raw\)", old_statement)
        if match:
            client.verify_download_hash(match.group(1), attachment["sha256"], attachment["size"])
            uploaded[attachment["filename"]] = match.group(1)
            continue
        local = source_path(source_root, attachment["sourcePath"])
        display_name = safe_display_name(attachment["filename"])
        suffix = Path(display_name).suffix.lower()
        mime = ({".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
                 ".gif": "image/gif", ".webp": "image/webp", ".bmp": "image/bmp",
                 ".avif": "image/avif"}.get(suffix, "application/octet-stream"))
        result = stream_local_asset(client, str(record["displayId"]), display_name, local,
                                    mime, attachment["size"], attachment["sha256"])
        uploaded[attachment["filename"]] = result["id"]
    return uploaded


def statement_branch(record, uploaded):
    sections = [{"type": "markdown", "title": "Statement",
                 "markdown": html_to_markdown_assets(record["bodyHtml"], uploaded)}]
    for index, sample in enumerate(record.get("samples", []), 1):
        sample_value = {"input": str(sample.get("inputData", "")),
                        "output": str(sample.get("outputData", ""))}
        if sample.get("explanation"):
            sample_value["explanation"] = str(sample["explanation"])
        sections.append({"type": "sample", "title": f"Sample {index}", "sample": sample_value})
    return {"branch": "Default", "language": "zh-CN", "title": record["title"],
            "statementMode": "custom", "sections": sections}


def upload_checker(client, s3, bucket, slug, record, editor):
    current = revision_of(editor).get("typeConfig", {})
    checker = current.get("checker", {}) if isinstance(current, dict) else {}
    source = checker.get("source", {}) if isinstance(checker, dict) else {}
    if source.get("fileId"):
        return source["fileId"]
    if not testcase_pairs(record):
        return None
    with tempfile.TemporaryDirectory(prefix="bzoj-checker-") as work:
        path = Path(work) / "checker.cpp"
        if record.get("checkerPath"):
            checker_entry = next(item for item in record["testFiles"]
                                 if item["path"] == record["checkerPath"])
            download_source_object(s3, bucket, checker_entry, path)
        else:
            path.write_text(generated_line_checker(), encoding="utf-8")
        files = client.get_files(slug)
        existing = {item.get("path"): item for item in list_items(files)}
        tree_path = "__judge__/checker.cpp"
        if tree_path in existing:
            item = existing[tree_path]
            expected_hash = file_sha256(path)
            actual_hash = item.get("checksum", "").removeprefix("sha256:").lower()
            if item.get("size") != path.stat().st_size or not actual_hash or actual_hash != expected_hash:
                raise ImportErrorSafe(f"existing checker path differs for displayId {record['displayId']}")
            return item["id"]
        items = client.upload_batch(slug, [tree_path], [path])
        result = list_items(items)
        if len(result) != 1 or result[0].get("path") != tree_path:
            raise ImportErrorSafe(f"checker upload response mismatch for displayId {record['displayId']}")
        return result[0]["id"]


def existing_uploaded(client, slug, record):
    result = client.get_files(slug)
    items = list_items(result)
    by_path = {}
    for item in items:
        path = item.get("path")
        if path:
            by_path[path] = item
    present = {}
    for entry in record["testFiles"]:
        if entry.get("path") == record.get("checkerPath"):
            continue
        current = by_path.get(entry["path"])
        if current is None:
            continue
        if current.get("size") != entry["size"]:
            raise ImportErrorSafe(f"existing BZOJ path has mismatched size: {entry['path']}")
        present[entry["path"]] = current["id"]
    return present


def chunks_by_size(entries):
    batch, size = [], 0
    for entry in entries:
        if batch and (size + entry["size"] > UPLOAD_CHUNK_BYTES or len(batch) >= MAX_FILES):
            yield batch
            batch, size = [], 0
        batch.append(entry)
        size += entry["size"]
        if size >= UPLOAD_CHUNK_BYTES:
            yield batch
            batch, size = [], 0
    if batch:
        yield batch


def upload_testdata_files(client, s3, bucket, slug, record, present):
    entries = [item for item in record["testFiles"]
               if item.get("path") != record.get("checkerPath") and item["path"] not in present]
    with tempfile.TemporaryDirectory(prefix="bzoj-testdata-") as work:
        for chunk in chunks_by_size(entries):
            disk_files = []
            for index, entry in enumerate(chunk):
                target = Path(work) / f"{len(disk_files):04d}.blob"
                download_source_object(s3, bucket, entry, target)
                disk_files.append(target)
            total = sum(entry["size"] for entry in chunk)
            if total > UPLOAD_CHUNK_BYTES:
                LARGE_UPLOAD_LOCK.acquire()
            try:
                records = client.upload_batch(slug, [entry["path"] for entry in chunk], disk_files)
            finally:
                if total > UPLOAD_CHUNK_BYTES:
                    LARGE_UPLOAD_LOCK.release()
            items = list_items(records)
            if len(items) != len(chunk):
                raise ImportErrorSafe(f"upload returned unexpected file count for displayId {record['displayId']}")
            for entry, item in zip(chunk, items):
                if item.get("path") != entry["path"] or item.get("size") != entry["size"]:
                    raise ImportErrorSafe(f"upload response did not match {entry['path']}")
                expected_hash = file_sha256(disk_files[chunk.index(entry)])
                actual_hash = item.get("checksum", "").removeprefix("sha256:").lower()
                if not actual_hash or actual_hash != expected_hash:
                    raise ImportErrorSafe(f"upload checksum mismatch for {entry['path']}")
                present[entry["path"]] = item["id"]
            for path in disk_files:
                path.unlink(missing_ok=True)
    return present


def import_one(record, bank_id, base, token, s3, bucket, source_root):
    display_id = record["displayId"]
    slug = str(display_id)
    client = ApiClient(base, token)
    existing = problem_detail(client, slug)
    if existing and existing.get("bankId") != bank_id:
        raise ImportErrorSafe(f"slug {slug} already belongs to a different problem bank; refusing overwrite")
    editor = None
    if existing:
        if existing.get("deletedAt"):
            raise ImportErrorSafe(f"slug {slug} is retracted; refusing to restore or overwrite it")
        editor = client.get_editor(slug)
        branches = revision_of(editor).get("branches", [])
        if branches and not any(branch.get("title") == record["title"] for branch in branches):
            raise ImportErrorSafe(f"existing BZOJ slug {slug} has a different title; refusing overwrite")
    uploaded = upload_source_assets(client, record, source_root, editor)
    initial_branch = statement_branch(record, uploaded)
    pairs = testcase_pairs(record)
    if not existing:
        create = {"bankId": bank_id, "slug": slug, "typeCode": "traditional",
                  "branches": [initial_branch],
                  "grants": [{"subjectKind": "domain", "subjectId": ROOT_DOMAIN,
                              "permission": "view", "effect": "allow",
                              "reason": "BZOJ imported archive problems are viewable sitewide"}],
                  "reason": f"BZOJ archive import ({display_id})"}
        if not pairs:
            create["languages"] = []
        config = record.get("typeConfig") or {}
        if isinstance(config.get("timeLimitMs"), int) and config["timeLimitMs"] >= 100:
            create["timeLimitMs"] = config["timeLimitMs"]
        if isinstance(config.get("memoryLimitKb"), int) and config["memoryLimitKb"] >= 1024:
            create["memoryLimitKb"] = config["memoryLimitKb"]
        client.data("POST", "/problems", payload=create,
                    headers={"Idempotency-Key": f"bzoj-create-{display_id}"})
        editor = client.get_editor(slug)
    present = existing_uploaded(client, slug, record)
    # Any already-present path must refer to the same source bytes. Fetch and
    # hash those source files before accepting them as resumable evidence.
    listed_files = {item.get("id"): item for item in list_items(client.get_files(slug))}
    for path, file_id in list(present.items()):
        source_entry = next(x for x in record["testFiles"] if x["path"] == path)
        with tempfile.NamedTemporaryFile(prefix="bzoj-verify-", delete=False) as tmp:
            temp_path = tmp.name
        try:
            download_source_object(s3, bucket, source_entry, temp_path)
            # The stored-file checksum is authoritative and must match source;
            # listing checksum may use a prefixed or unprefixed SHA-256.
            listed = listed_files.get(file_id, {})
            expected = listed.get("checksum", "").removeprefix("sha256:").lower()
            if (listed.get("category") != "problem_file" or not expected or
                    file_sha256(temp_path) != expected):
                raise ImportErrorSafe(f"existing BZOJ path has mismatched checksum: {path}")
        finally:
            os.unlink(temp_path)
    present = upload_testdata_files(client, s3, bucket, slug, record, present)
    checker_id = upload_checker(client, s3, bucket, slug, record, client.get_editor(slug))
    # Refresh the editor revision after file-tree operations, then write the
    # entire judging configuration and ordered testcase snapshot once.
    editor = client.get_editor(slug)
    payload = editor_payload(record, editor, present, checker_id)
    config = record.get("typeConfig") or {}
    if isinstance(config.get("timeLimitMs"), int):
        payload["timeLimitMs"] = 1000 if config["timeLimitMs"] == 0 else config["timeLimitMs"]
    if isinstance(config.get("memoryLimitKb"), int) and config["memoryLimitKb"] >= 1024:
        payload["memoryLimitKb"] = config["memoryLimitKb"]
    if existing and is_complete(client, existing, editor, payload, present):
        return {"displayId": display_id, "slug": slug, "status": "already-complete",
                "testcases": len(pairs), "files": len(record["testFiles"]),
                "attachments": len(record["statementAttachments"]),
                "timeLimitFallbackMs": 1000 if config.get("timeLimitMs") == 0 else None}
    client.data("PATCH", f"/problems/{slug}/editor", payload=payload,
                headers={"Idempotency-Key": f"bzoj-editor-{display_id}-v{editor['version']}"})
    editor = client.get_editor(slug)
    client.data("POST", f"/problems/{slug}/publish",
                payload={"expectedRevision": editor["version"],
                         "reason": f"BZOJ archive import ({display_id})"},
                headers={"Idempotency-Key": f"bzoj-publish-{display_id}-v{editor['version']}"})
    return {"displayId": display_id, "slug": slug, "status": "published",
            "testcases": len(pairs), "files": len(record["testFiles"]),
            "attachments": len(record["statementAttachments"]),
            "timeLimitFallbackMs": 1000 if config.get("timeLimitMs") == 0 else None}


def is_complete(client, problem, editor, desired_patch, uploaded):
    revision = revision_of(editor)
    if not problem.get("publishedRevisionId") or problem.get("publishedRevisionId") != revision.get("id"):
        return False
    if revision.get("typeCode") != "traditional" or revision.get("branches") != desired_patch["branches"]:
        return False
    for key in ("timeLimitMs", "memoryLimitKb"):
        if key in desired_patch and revision.get(key) != desired_patch[key]:
            return False
    if desired_patch.get("typeConfig") and revision.get("typeConfig") != desired_patch["typeConfig"]:
        return False
    if not testcase_pairs_from_patch_match(client, problem["slug"], desired_patch):
        return False
    root_grant = any(g.get("subjectKind") == "domain" and g.get("subjectId") == ROOT_DOMAIN and
                     g.get("permission") == "view" and g.get("effect") == "allow"
                     for g in problem.get("grants", []))
    return root_grant


def testcase_pairs_from_patch_match(client, slug, desired_patch):
    try:
        current = client.data("GET", f"/problems/{slug}/editor/testdata")
    except ImportErrorSafe:
        return False
    groups = current.get("groups", []) if isinstance(current, dict) else []
    expected = desired_patch.get("testdata", {"subtaskMode": False, "groups": []})
    if current.get("subtaskMode") != expected.get("subtaskMode") or len(groups) != len(expected.get("groups", [])):
        return False
    def asset_id(case, key):
        value = case.get(key)
        return value.get("fileId") if isinstance(value, dict) else None
    for current_group, expected_group in zip(groups, expected.get("groups", [])):
        if current_group.get("name") != expected_group.get("name"):
            return False
        actual_cases, expected_cases = current_group.get("cases", []), expected_group.get("cases", [])
        if len(actual_cases) != len(expected_cases):
            return False
        for actual, wanted in zip(actual_cases, expected_cases):
            if (actual.get("type") != wanted.get("type") or
                    asset_id(actual, "input") != asset_id(wanted, "input") or
                    asset_id(actual, "expectedOutput") != asset_id(wanted, "expectedOutput")):
                return False
    return True


def selftest():
    sample = {"_line": 1, "source": "bzojch", "displayId": 1000, "typeCode": "traditional",
              "title": "sample", "bodyHtml": '<main><img src="../file/a.png"></main>',
              "statementAttachments": [{"filename": "a.png", "sourcePath": "file/a.png",
                                        "size": 3, "sha256": "000"}],
              "testFiles": [{"path": "10.in", "uuid": "00000000-0000-0000-0000-000000000000", "size": 1},
                            {"path": "10.out", "uuid": "00000000-0000-0000-0000-000000000001", "size": 1}],
              "typeConfig": {"timeLimitMs": 1000, "memoryLimitKb": 1024,
                             "comparison": {"type": "lines", "caseSensitive": False}},
              "testGroups": [{"name": "default", "cases": [{"inputPath": "10.in", "outputPath": "10.out"}]}],
              "samples": [{"inputData": "1 2", "outputData": "3"}], "limitations": []}
    validate_record(sample)
    pairs = testcase_pairs(sample)
    if len(pairs) != 1 or pairs[0][0] != "10":
        raise ImportErrorSafe("case ordering fixture failed")
    branch = statement_branch(sample, {"a.png": "00000000-0000-0000-0000-000000000002"})
    markdown = branch["sections"][0]["markdown"]
    if (branch["statementMode"] != "custom" or len(branch["sections"]) != 2 or
            "../file/" in markdown or "![a.png](/files/00000000-0000-0000-0000-000000000002/raw)" not in markdown):
        raise ImportErrorSafe("statement attachment fixture failed")

    class UploadFixture(BaseHTTPRequestHandler):
        received = None

        def log_message(self, _format, *args):
            return

        def do_GET(self):
            data = json.dumps({"data": {"version": 9}}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_POST(self):
            body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
            UploadFixture.received = (self.headers.get("If-Match"), self.headers.get("Content-Type"), body)
            payload = json.dumps({"data": {"items": [{"id": "00000000-0000-0000-0000-000000000003",
                                                        "path": "case 1/10.in", "size": 5}]}}).encode()
            self.send_response(201)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)

    with tempfile.TemporaryDirectory(prefix="bzoj-upload-selftest-") as temp:
        blob = Path(temp) / "sample.bin"
        blob.write_bytes(b"input")
        server = ThreadingHTTPServer(("127.0.0.1", 0), UploadFixture)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            client = ApiClient(f"http://127.0.0.1:{server.server_port}", "fixture-token")
            response = client.upload_batch("77", ["case 1/10.in"], [blob])
        finally:
            server.shutdown()
            thread.join(timeout=3)
            server.server_close()
        if response.get("items", [{}])[0].get("path") != "case 1/10.in":
            raise ImportErrorSafe("multipart upload response fixture failed")
        if not UploadFixture.received:
            raise ImportErrorSafe("multipart upload was not sent")
        match, content_type, body = UploadFixture.received
        if (match != '"9"' or not (content_type or "").startswith("multipart/form-data;") or
                b'name="operationId"' not in body or b'name="path"' not in body or
                b'filename="10.in"' not in body or b"input" not in body):
            raise ImportErrorSafe("multipart upload fields or If-Match fixture failed")

    root = Path(__file__).resolve().parents[2]
    include = root / "judger" / "assets" / "testlib"
    compiler = os.environ.get("CXX", "g++")
    with tempfile.TemporaryDirectory(prefix="bzoj-checker-selftest-") as temp:
        work = Path(temp)
        source, binary = work / "checker.cpp", work / "checker"
        source.write_text(generated_line_checker(), encoding="utf-8")
        compiled = subprocess.run([compiler, "-std=c++17", "-O2", "-I", str(include),
                                   str(source), "-o", str(binary)],
                                  stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        if compiled.returncode:
            raise ImportErrorSafe("generated checker compilation failed")
        inp, out, ans = work / "input", work / "output", work / "answer"
        inp.write_text("case\n", encoding="ascii")
        out.write_bytes(b"Answer \t\r\n\n")
        ans.write_bytes(b"answer\n")
        accepted = subprocess.run([str(binary), str(inp), str(out), str(ans)],
                                  stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        if accepted.returncode != 0:
            detail = (accepted.stdout + accepted.stderr).decode("utf-8", "replace")[:160]
            raise ImportErrorSafe(f"generated checker positive fixture failed (exit {accepted.returncode}): {detail}")
        out.write_bytes(b"answer\nextra\n")
        rejected = subprocess.run([str(binary), str(inp), str(out), str(ans)],
                                  stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        if rejected.returncode == 0:
            raise ImportErrorSafe("generated checker negative fixture failed")
    print("selftest ok: testcase paths, statement attachments, multipart upload, generated checker")


def append_summary(path, result):
    Path(path).parent.mkdir(parents=True, exist_ok=True)
    with open(path, "a", encoding="utf-8") as stream:
        stream.write(json.dumps(result, ensure_ascii=False, sort_keys=True) + "\n")


def run_bounded(records, workers, function):
    iterator = iter(records)
    pending = set()
    with ThreadPoolExecutor(max_workers=workers, thread_name_prefix="bzoj-import") as pool:
        def fill():
            while len(pending) < workers * 2:
                try:
                    record = next(iterator)
                except StopIteration:
                    return
                pending.add(pool.submit(function, record))
        fill()
        while pending:
            done, pending_now = wait(pending, return_when=FIRST_COMPLETED)
            pending = set(pending_now)
            for future in done:
                yield future.result()
            fill()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("manifest", nargs="?", help="prepared BZOJ JSONL manifest")
    parser.add_argument("--base", default="http://127.0.0.1:8080")
    parser.add_argument("--token-file", help="mode-0600 private API bearer token")
    parser.add_argument("--source-endpoint")
    parser.add_argument("--source-bucket")
    parser.add_argument("--source-secret-file", help="mode-0600 JSON source credentials")
    parser.add_argument("--source-dir",
                        help="read-only bzojch checkout for statement media")
    parser.add_argument("--inventory",
                        help="read-only [uuid,size] inventory used by preflight")
    parser.add_argument("--summary", default="bzoj-import-summary.jsonl",
                        help="append-only local status evidence during --apply")
    parser.add_argument("--concurrency", type=int, default=3,
                        help="problem workers, from 1 to 6")
    parser.add_argument("--apply", action="store_true", help="perform writes through the authenticated API")
    parser.add_argument("--limit", type=int, default=0)
    parser.add_argument("--only", help="comma-separated display IDs")
    parser.add_argument("--selftest", action="store_true", help="verify testcase mapping and generated checker offline")
    args = parser.parse_args()
    try:
        if args.selftest:
            selftest()
            return 0
        if not args.manifest:
            raise ImportErrorSafe("manifest path is required unless --selftest is selected")
        if not args.source_dir:
            raise ImportErrorSafe("--source-dir is required for manifest preflight and apply")
        if args.inventory and not Path(args.inventory).is_file():
            raise ImportErrorSafe("--inventory was provided but is not a readable file")
        if args.limit < 0 or not 1 <= args.concurrency <= 6:
            raise ImportErrorSafe("--limit must be nonnegative and --concurrency must be 1..6")
        only = {int(v) for v in args.only.split(",")} if args.only else None
        if only and any(v < MIN_ID or v > MAX_ID for v in only):
            raise ImportErrorSafe(f"--only IDs must be within {MIN_ID}..{MAX_ID}")
        records = load_manifest(args.manifest)
        selected, errors = validate_manifest(records, only, args.limit)
        for error in errors:
            print(f"ERROR: {error}", file=sys.stderr)
        print(f"manifest={len(records)} selected={len(selected)} errors={len(errors)}")
        if errors:
            return 2
        inventory = load_inventory(args.inventory) if args.inventory and Path(args.inventory).is_file() else {}
        preflight_errors, statement_only = preflight_records(selected, args.source_dir, inventory)
        for error in preflight_errors:
            print(f"ERROR: {error}", file=sys.stderr)
        print(f"preflight: checked={len(selected)} statement_only={len(statement_only)} "
              f"unmatched_or_invalid={len(preflight_errors)} inventory={len(inventory)}")
        if preflight_errors:
            return 2
        if not args.apply:
            print("preflight only; no API or target writes performed")
            return 0
        if not args.token_file:
            raise ImportErrorSafe("--token-file is required with --apply")
        token = read_token(args.token_file)
        client = ApiClient(args.base, token)
        bank_id = ensure_bzoj_bank(client)
        s3, bucket = source_client(args.source_endpoint, args.source_bucket, args.source_secret_file)
        failures = []

        def process(record):
            try:
                return import_one(record, bank_id, args.base, token, s3, bucket, args.source_dir)
            except ImportErrorSafe as exc:
                message = str(exc)
            except Exception as exc:
                message = f"{type(exc).__name__}: import operation failed"
            return {"displayId": record["displayId"], "slug": str(record["displayId"]),
                    "status": "failed", "error": message}

        succeeded = 0
        for outcome in run_bounded(selected, args.concurrency, process):
            print(json.dumps(outcome, ensure_ascii=False, sort_keys=True))
            append_summary(args.summary, outcome)
            if outcome.get("status") == "failed":
                failures.append(outcome)
            else:
                succeeded += 1
        print(f"apply complete: succeeded={succeeded} failed={len(failures)} "
              f"statement_only={len(statement_only)} summary={args.summary}")
        return 1 if failures else 0
    except ImportErrorSafe as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return 2
    except ValueError:
        parser.error("--only must be comma-separated integer display IDs")


if __name__ == "__main__":
    raise SystemExit(main())
