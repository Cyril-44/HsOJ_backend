#!/usr/bin/env python3
"""TopCoder SRM problem importer for HsOJ.

Source: the https://topcoder.bgcoder.com community mirror — every statement
from SRM/TCO/TCCC 2001-2024 as print.php?id=N (N = 1..6471).  The print
pages lay out all structured examples with explanations; they appear as
Example sections and are also test cases. Test data includes every SRM system
test from /tests/{pm}.html when available, appended after examples without
dropping duplicates. Early-era problems use examples only. The original archive pm id is recovered from each page's
print-meta, so slugs are tc<pm>.

Each problem imports as a traditional problem with a hidden C++ grader in
the typeConfig wrap: the grader reads the method parameters from stdin in
lenient TopCoder notation (parameters on one line or many, list elements
wrapped across lines — {"a",
 "b"} reads the same as {"a","b"}), calls the solution class and prints
the return value in canonical TopCoder notation.  Expected outputs are
normalized to that same canonical form, so judging lines up.  See
tc_grader.py for the grammar.

API flow (current editor contract): problems are created with one en-US
branch of custom sections; the test-data set and any refreshes go through
PATCH /problems/{slug}/editor with expectedRevisions optimistic concurrency
(testdata module; large case sets use immutable UUID file assets) and are then published via POST
/problems/{slug}/publish.  Problems land in the script-created TopCoder
bank.

Usage:
  python3 scripts/import_topcoder.py --base http://127.0.0.1:8080 \
      --email admin@example.com --password ... [--limit 100] \
      [--concurrency 4] [--sleep 0.2] [--force] [--state topcoder-import-state.json] \
      [--dry-run] [--preflight] [--selftest]

--selftest runs the offline grader/normalizer checks (no network, no API).
--dry-run parses selected mirror entries without API or resume-state writes;
source HTML is cached privately for repeatability. --preflight scans the
entire mirror, independent of --limit, and populates that cache for apply.
Real runs are resumable via the separate TopCoder state file (keyed by
the archive statement id): already-imported problems are skipped; with
--force they are refreshed in place (a new editor revision republishing
statement sections, tags/difficulty, the grader and the full test-data
set; history is preserved, and a problem the server no longer knows is
recreated).
"""

import argparse
import hashlib
import html
import json
import os
import pathlib
import re
import secrets
import sys
import threading
import time
import tempfile
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor

sys.path.insert(0, __file__.rsplit("/", 1)[0] if "/" in __file__ else ".")
import tc_grader

# Community mirror with full statements (print.php?id=N, N = 1..6471);
# used since archive.topcoder.com went dark (it redirects to the marketing
# site).  Each print page carries the original archive pm id in its
# print-meta block, so imported slugs (tc<pm>) match the historical ids.
BGCODER_BASE = "https://topcoder.bgcoder.com"
BGCODER_HOME = BGCODER_BASE + "/"
BGCODER_FIRST_ID = 1
BGCODER_LAST_ID = 6471
BGCODER_PRINT = BGCODER_BASE + "/print.php?id={}"
# Full SRM system tests per problem, keyed by the archive pm id; only
# problems whose tests the archive published have a page (early-era
# problems 404 and fall back to the statement examples as test data).
BGCODER_TESTS = BGCODER_BASE + "/tests/{}.html"
# Kept only for the Info link of mirror-fallback ids (no archive pm id on
# the print page).
ARCHIVE_STATEMENT = "https://archive.topcoder.com/ProblemStatement/pm/{}"
BROWSER_UA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36"
MAX_TAGS = 16
SOURCE_CACHE_DIR = None


def http_get(url, timeout=30, retries=3, ua="hsoj-importer/1.0"):
    cache_path = None
    if SOURCE_CACHE_DIR:
        cache_key = hashlib.sha256(url.encode("utf-8")).hexdigest()
        cache_path = pathlib.Path(SOURCE_CACHE_DIR) / f"{cache_key}.cache"
        if cache_path.is_file():
            return cache_path.read_bytes()
        if cache_path.with_suffix(".404").is_file():
            raise urllib.error.HTTPError(url, 404, "cached missing source page", {}, None)
    last = None
    for attempt in range(retries):
        try:
            req = urllib.request.Request(url, headers={"User-Agent": ua})
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                body = resp.read()
                if cache_path:
                    cache_path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
                    fd, temp_name = tempfile.mkstemp(prefix=".fetch-", dir=cache_path.parent)
                    try:
                        with os.fdopen(fd, "wb") as stream:
                            stream.write(body)
                            stream.flush()
                            os.fsync(stream.fileno())
                        os.replace(temp_name, cache_path)
                    finally:
                        try:
                            os.unlink(temp_name)
                        except FileNotFoundError:
                            pass
                return body
        except urllib.error.HTTPError as exc:
            if exc.code == 404:
                if cache_path:
                    cache_path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
                    cache_path.with_suffix(".404").touch(mode=0o600, exist_ok=True)
                    cache_path.with_suffix(".404").chmod(0o600)
                raise
            last = exc
        except Exception as exc:  # noqa: BLE001 - retry any transport error
            last = exc
            if attempt + 1 < retries:
                time.sleep(1.5 * (attempt + 1))
    raise RuntimeError(f"GET {url} failed after {retries} attempts: {last}")


def strip_tags(fragment):
    text = re.sub(r"<[^>]+>", "\n", fragment)
    text = html.unescape(text)
    lines = [line.strip() for line in text.split("\n")]
    return [line for line in lines if line]


# ---------------------------------------------------------------------------
# Mirror parsing


def parse_bgcoder_index(data):
    """Homepage id-list: one placeholder entry per print.php?id=N link."""
    ids = sorted({int(m) for m in re.findall(r'print\.php\?id=(\d+)', data)})
    expected = set(range(BGCODER_FIRST_ID, BGCODER_LAST_ID + 1))
    missing = expected.difference(ids)
    if missing:
        raise RuntimeError(f"Bgcoder index is incomplete: {len(missing)} ids missing; first: {min(missing)}")
    return [{"bg_id": i} for i in ids]


def clean_bgcoder_statement(statement):
    """Old problems (<=2003) render the statement as one big <pre> dump
    with a literal "PROBLEM STATEMENT" header inside; unwrap the fence the
    markdown converter adds and drop the header line."""
    if statement.startswith("```\n") and statement.endswith("\n```") \
            and statement.count("```") == 2:
        statement = statement[4:-4]
    lines = statement.split("\n")
    if lines and lines[0].strip().upper() == "PROBLEM STATEMENT":
        lines = lines[1:]
        while lines and not lines[0].strip():
            lines = lines[1:]
    return "\n".join(lines).strip()


def parse_bgcoder(data, bg_id):
    """Parse one print.php page into the import-entry shape (keyed by the
    original archive pm id) plus the parsed statement fields under _parsed."""
    title = re.search(r"<title>(.*?)</title>", data, re.S)
    if not title or "Problem not found" in title.group(0):
        return None
    parsed = parse_statement(data)
    parsed["statement"] = clean_bgcoder_statement(parsed["statement"])

    # print-meta dl: date / original pm+rd urls / writer / categories.
    # Scoped to the print-meta block — the Definition dl above it pairs
    # dt without dd ((be sure your method is public)) that would mis-pair
    # across sections otherwise.
    meta = {}
    if m := re.search(r'<dl class="print-meta">(.*?)</dl>', data, re.S):
        meta = dict(re.findall(r"<dt>(.*?)</dt>\s*<dd>(.*?)</dd>", m.group(1), re.S))
        meta = {re.sub(r"<[^>]+>", "", k).strip(): re.sub(r"<[^>]+>", "", v).strip()
                for k, v in meta.items()}
    statement_id = ""
    if url := meta.get("Problem url", ""):
        if m := re.search(r"pm/(\d+)", url):
            statement_id = m.group(1)
    if not statement_id:
        # No archive link on the page: fall back to the mirror id so the
        # slug is still deterministic (tc + b + bg id).
        statement_id = f"b{bg_id}"

    # Round + division from the <title> ("used in SRM 604 (Division II
    # Level Two)") and the stat-div chip ("Division II · Level 2 · 500 pts").
    round_name = ""
    if m := re.search(r'used in (.*?) \(', title.group(1)):
        round_name = html.unescape(m.group(1)).strip()
    div1_level, div2_level = "", ""
    if chip := re.search(r'class="stat-div">(.*?)</span>', data, re.S):
        chip = html.unescape(re.sub(r"<[^>]+>", "", chip.group(1)))
        if m := re.search(r"Division I\s*·\s*Level\s*(\d+)", chip):
            div1_level = m.group(1)
        if m := re.search(r"Division II\s*·\s*Level\s*(\d+)", chip):
            div2_level = m.group(1)

    name = html.unescape(re.search(r'<h1[^>]*>(.*?)</h1>', data, re.S).group(1)).strip()
    categories = [c.strip() for c in meta.get("Categories", "").split(",") if c.strip()]
    return {
        "bg_id": bg_id,
        "statement_id": statement_id,
        "name": name,
        "round": round_name,
        "date": meta.get("Date", ""),
        "writer": meta.get("Writer", ""),
        "categories": categories,
        "div1_level": div1_level,
        "div2_level": div2_level,
        "_parsed": parsed,
    }


def fetch_system_tests(entry):
    """All SRM system-test cases when the mirror lists them for this
    problem; None otherwise (early-era problems have no tests page — the
    archive never published their tests).  Same <li><div> layout as
    statement examples, legacy table layout as fallback."""
    if entry["statement_id"].startswith("b"):
        return None  # mirror-fallback id: no tests page
    try:
        # A genuine 404 means this archive entry has no published system
        # tests. Transport/server failures must fail preflight, never silently
        # downgrade the corpus to examples.
        raw = http_get(BGCODER_TESTS.format(entry["statement_id"]), timeout=60,
                       retries=1, ua=BROWSER_UA).decode("utf-8", "replace")
    except urllib.error.HTTPError as exc:
        if exc.code == 404:
            return None
        raise RuntimeError(f"system tests request failed for {entry['statement_id']}: HTTP {exc.code}") from exc
    fragment = re.search(r"<h3[^>]*>.*?</h3>(.*)", raw, re.S)
    if not fragment:
        return None
    cases = parse_examples(fragment.group(1)) or parse_examples_legacy(fragment.group(1))
    if not cases:
        raise RuntimeError(f"system tests page for {entry['statement_id']} contains no parseable cases")
    invalid = [i for i, case in enumerate(cases, 1) if not case["input"] or case["expected"] == ""]
    if invalid:
        raise RuntimeError(f"system tests for {entry['statement_id']} contain invalid cases: {invalid[:5]}")
    return cases


# ---------------------------------------------------------------------------
# Statement parsing


def parse_statement(data):
    """Extract structured content from one statement page."""
    body = re.sub(r"<script.*?</script>", "", data, flags=re.S)

    # Every section runs to the next <h3> (pages may omit Notes/Constraints).
    def section(name):
        match = re.search(r"<h3\b[^>]*>\s*" + name + r".*?</h3>(.*?)(?=<h3\b|$)",
                          body, re.S | re.I)
        return match.group(1) if match else ""

    statement_html = section("Problem Statement")
    definition_html = section("Definition")
    notes_html = section("Notes")
    constraints_html = section("Constraints")
    examples_html = re.search(
        r"<h3\b[^>]*>\s*Examples.*?</h3>(.*?)(?=<h3\b|$)", body, re.S | re.I)

    examples_fragment = examples_html.group(1) if examples_html else ""
    return {
        "statement": html_to_markdown(statement_html),
        "definition": parse_definition(definition_html),
        "notes": parse_list_section(notes_html),
        "constraints": parse_list_section(constraints_html),
        "examples": (parse_examples(examples_fragment)
                     or parse_examples_legacy(examples_fragment)
                     or parse_old_plain_examples(html_to_markdown(statement_html))),
    }


def parse_old_plain_examples(statement):
    """Extract equation-style examples from the earliest pre-2004 prose pages."""
    match = re.search(r"\bExample(?:s)?\s*:?\s*(.*?)(?=\bHere (?:is|are) (?:the )?method signature\b|$)",
                      statement, re.S | re.I)
    if not match:
        return []
    body = match.group(1)
    out = []
    # Explicit input/output blocks from the earliest archive statement format.
    for item in re.finditer(r"\bInput\s*:\s*([^\n]+)\s*\n\s*Output\s*:\s*([^\n]+)", body, re.I):
        out.append({"input": [item.group(1).strip()], "expected": item.group(2).strip(), "explanation": ""})
    if out:
        return out

    # One-argument examples written as `argument - should return value` or
    # `argument -> value` are unambiguous and preserve the original tokens.
    lines = body.splitlines()
    for line_no, line in enumerate(lines):
        pair = re.match(r"^\s*(.*?)\s+-\s+should return\s+(\S+)\s*$", line, re.I)
        if not pair and line.count("->") == 1:
            pair = re.match(r"^\s*(.*?)\s*->\s*(\S+)\s*$", line)
        if pair and pair.group(1) and pair.group(2):
            out.append({"input": [pair.group(1).strip()], "expected": pair.group(2).strip(), "explanation": ""})
    if out:
        return out

    # Several pages spell out all argument values and the result explicitly.
    args = []
    for line_no, line in enumerate(lines):
        item = re.match(r"^\s*Arg\s*\d+\s*=\s*(.*?)\s*$", line, re.I)
        if item:
            args.append(item.group(1))
        elif re.match(r"^\s*Should return\s*:", line, re.I):
            value = re.sub(r"^\s*Should return\s*:\s*", "", line, flags=re.I).strip()
            if not value:
                for candidate in lines[line_no + 1:]:
                    if candidate.strip():
                        value = candidate.strip()
                        break
            if args:
                out.append({"input": args, "expected": value, "explanation": ""})
                args = []
    if out:
        return out

    # Bare `input = output` rows are safe only if the whole Example block is
    # made of such rows; this avoids mistaking explanatory arithmetic for tests.
    lines = [line.strip() for line in body.splitlines() if line.strip()]
    pairs = [re.match(r"^(.*?)\s+=\s+(.*?)$", line) for line in lines]
    if lines and all(pair and pair.group(1) and pair.group(2) for pair in pairs):
        return [{"input": [pair.group(1)], "expected": pair.group(2), "explanation": ""}
                for pair in pairs]
    return []


IMAGE_HOST_FALLBACK = "https://community.topcoder.com"


def rewrite_image_url(src):
    """Archive pages point images at hosts that 301 into nowhere; the
    community host serves the originals."""
    if src.startswith("//"):
        return "https:" + src
    if src.startswith("http://www.topcoder.com/"):
        return src.replace("http://www.topcoder.com", IMAGE_HOST_FALLBACK)
    if src.startswith("/contest/problem/"):
        return IMAGE_HOST_FALLBACK + src
    if src.startswith("http://www.topcoder.com/"):
        return src.replace("http://www.topcoder.com", IMAGE_HOST_FALLBACK)
    if src.startswith("/"):
        return IMAGE_HOST_FALLBACK + src
    return src


def html_to_markdown(html_fragment):
    """Convert a TopCoder statement fragment to Markdown: bold/italic,
    preformatted blocks, lists, links and images survive; the rest is
    taken verbatim (no paraphrasing)."""
    text = html_fragment
    # Images first (with host fallback), before tag stripping.
    def image_tag(match):
        src = rewrite_image_url(html.unescape(match.group(1)))
        return f"\n![statement image]({src})\n"
    text = re.sub(r'<img[^>]+src="([^"]+)"[^>]*>', image_tag, text)
    # Preformatted blocks: park them so inline rewriting cannot touch them.
    pre_blocks = []

    def park_pre(match):
        inner = html.unescape(re.sub(r"<[^>]+>", "", match.group(1)))
        pre_blocks.append(inner.strip("\n"))
        return f"\n\x00PRE{len(pre_blocks) - 1}\x00\n"
    text = re.sub(r"<pre>(.*?)</pre>", park_pre, text, flags=re.S)
    # Inline formatting.
    text = re.sub(r"<(?:b|strong)>(.*?)</(?:b|strong)>", r"**\1**", text, flags=re.S)
    text = re.sub(r"<(?:i|em)>(.*?)</(?:i|em)>", r"*\1*", text, flags=re.S)
    text = re.sub(r'<a[^>]+href="([^"]+)"[^>]*>(.*?)</a>',
                  lambda m: f"[{m.group(2)}]({html.unescape(m.group(1))})",
                  text, flags=re.S)
    # Lists and paragraphs.
    text = re.sub(r"<li[^>]*>", "\n- ", text)
    text = re.sub(r"</(?:li|p|div|h\d|ul|ol)>", "\n", text)
    text = re.sub(r"<br\s*/?>", "\n", text)
    text = re.sub(r"<[^>]+>", "", text)
    text = html.unescape(text)
    # Restore pre blocks as fenced code.
    for i, block in enumerate(pre_blocks):
        text = text.replace(f"\x00PRE{i}\x00", "\n```\n" + block + "\n```\n")
    # Tidy whitespace: collapse blank runs, trim lines.
    lines = [line.rstrip() for line in text.split("\n")]
    out = []
    for line in lines:
        if line.strip() == "" and (not out or out[-1] == ""):
            continue
        out.append(line)
    return "\n".join(out).strip()


def parse_definition(html_fragment):
    """Definition sections are <dl><dt>key</dt><dd>value</dd>...</dl>; the
    pre-2004 pages on the bgcoder mirror use two-cell table rows
    ("Class:" | value) instead.  Both normalize to the same dict."""
    # Some early print pages have an unrelated metadata <dl> after Definition;
    # prefer the explicit two-cell TopCoder table when present.
    pairs = re.findall(r'<td[^>]*>([A-Za-z][A-Za-z ]*?:)\s*</td>\s*<td[^>]*>(.*?)</td>',
                       html_fragment, re.S)
    if not pairs:
        pairs = re.findall(r"<dt>(.*?)</dt>\s*<dd>(.*?)</dd>", html_fragment, re.S)
    definition = {}
    for key, value in pairs:
        key = re.sub(r"\s+", " ", html.unescape(re.sub(r"<[^>]+>", " ", key))).strip().rstrip(":")
        value = re.sub(r"\s+", " ", html.unescape(re.sub(r"<[^>]+>", " ", value))).strip()
        if key and not key.startswith("("):
            definition[key] = value
    return definition


def parse_examples(html_fragment):
    """Each <li> holds: parameter lines..., 'Returns: X', optional prose."""
    examples = []
    for item in re.findall(r"<li><div>(.*?)</div></li>", html_fragment, re.S):
        paragraphs = re.findall(r"<p>(.*?)</p>", item, re.S)
        rendered = [html.unescape(re.sub(r"<[^>]+>", " ", p)).strip() for p in paragraphs]
        rendered = [p for p in rendered if p != ""]
        input_lines, expected, explanation = [], None, ""
        for paragraph in rendered:
            if paragraph.startswith("Returns:"):
                expected = paragraph[len("Returns:"):].strip()
                continue
            if expected is not None:
                explanation = (explanation + "\n" + paragraph).strip()
            else:
                input_lines.append(paragraph)
        if expected is None and input_lines:
            # Degenerate layout: last line may carry the Returns inline.
            joined = "\n".join(input_lines)
            if "\nReturns:" in joined or joined.startswith("Returns:"):
                continue
        examples.append({
            "input": input_lines,
            "expected": expected or "",
            "explanation": explanation,
        })
    return examples


def parse_list_section(html_fragment):
    """Constraints/Notes: new layout = <li> items; legacy layout (pre-2004
    pages on the bgcoder mirror) = two-cell rows with a '-' bullet."""
    rows = re.findall(r'<td align="center"[^>]*>\s*-\s*</td>\s*<td[^>]*>(.*?)</td>',
                      html_fragment, re.S)
    if rows:
        out = []
        for row in rows:
            text = html.unescape(re.sub(r"<[^>]+>", " ", row))
            out.append(re.sub(r"\s+", " ", text).strip())
        return [row for row in out if row]
    return strip_tags(html_fragment)


def parse_examples_legacy(html_fragment):
    """Pre-2004 community layout: each example opens with an ordinal cell
    ('0)'), parameters arrive one <pre> per row, 'Returns:' is its own
    <pre>, and the explanation (optional) sits in a trailing colspan=2
    cell.  Used when the modern <li><div> layout finds nothing."""
    examples = []
    blocks = re.split(r'<td align="center" nowrap[^>]*>\s*\d+\)\s*</td>', html_fragment)[1:]
    for block in blocks:
        block = block.split("<td align=")[0]
        match = re.search(r"<pre>\s*Returns:(.*?)</pre>", block, re.S)
        inputs, expected, explanation = [], "", ""
        if match:
            expected = html.unescape(match.group(1)).strip()
            head = block[:match.start()]
            tail = block[match.end():]
            if cell := re.search(r'<td colspan="2"[^>]*>(.*?)</td>', tail, re.S):
                explanation = "\n".join(strip_tags(cell.group(1)))
        else:
            head = block
        inputs = [html.unescape(x).strip()
                  for x in re.findall(r"<pre>(.*?)</pre>", head, re.S)]
        inputs = [x for x in inputs if x != ""]
        if expected == "" and not inputs:
            continue
        examples.append({"input": inputs, "expected": expected, "explanation": explanation})
    return examples


# ---------------------------------------------------------------------------
# HsOJ API client (current editor contract)


class HsOJClient:
    def __init__(self, base, token):
        self.base = base.rstrip("/")
        self.token = token

    def request(self, method, path, payload=None, idempotency_key=None):
        data = json.dumps(payload).encode() if payload is not None else None
        if data and len(data) > 2 * 1024 * 1024:
            raise RuntimeError(f"{method} {path} JSON body exceeds API 2 MiB limit ({len(data)} bytes)")
        req = urllib.request.Request(self.base + path, data=data, method=method)
        req.add_header("Authorization", "Bearer " + self.token)
        req.add_header("Content-Type", "application/json")
        if idempotency_key:
            req.add_header("Idempotency-Key", idempotency_key)
        try:
            with urllib.request.urlopen(req, timeout=120) as resp:
                body = resp.read()
        except urllib.error.HTTPError as exc:
            detail = exc.read().decode("utf-8", "replace")
            code, message = "", detail[:300]
            try:
                parsed = json.loads(detail)
                code = parsed.get("error", {}).get("code", "")
                message = parsed.get("error", {}).get("message", detail[:300])
            except (ValueError, AttributeError):
                pass
            raise RuntimeError(
                f"{method} {path} -> HTTP {exc.code} [{code or 'no-code'}]: {message}"
            ) from None
        return json.loads(body) if body else {}

    def login(self, email, password):
        result = self.request("POST", "/auth/login", {"email": email, "password": password})
        self.token = result["data"]["accessToken"]
        return self.token

    def upload_testdata(self, slug, name, content):
        """Stream one immutable testcase file; multipart uploads bypass JSON caps."""
        boundary = "----HsOJImport" + secrets.token_hex(16)
        chunks = []
        for field, value in (("category", "testdata"), ("problemSlug", slug), ("name", name),
                             ("contentType", "text/plain; charset=utf-8")):
            chunks.extend([f"--{boundary}\r\nContent-Disposition: form-data; name=\"{field}\"\r\n\r\n".encode(),
                           value.encode("utf-8"), b"\r\n"])
        chunks.extend([f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"{name}\"\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n".encode(),
                       content.encode("utf-8"), b"\r\n", f"--{boundary}--\r\n".encode()])
        req = urllib.request.Request(self.base + "/personal/files/upload", data=b"".join(chunks), method="POST")
        req.add_header("Authorization", "Bearer " + self.token)
        req.add_header("Content-Type", f"multipart/form-data; boundary={boundary}")
        captcha = os.environ.get("HSOJ_IMPORT_RECAPTCHA_TOKEN", "")
        if captcha:
            req.add_header("X-Recaptcha-Token", captcha)
        try:
            with urllib.request.urlopen(req, timeout=180) as resp:
                result = json.loads(resp.read())
        except urllib.error.HTTPError as exc:
            detail = exc.read().decode("utf-8", "replace")[:500]
            raise RuntimeError(f"POST /personal/files/upload -> HTTP {exc.code}: {detail}") from None
        return result["data"]["id"]

    def create_problem(self, payload, key):
        result = self.request("POST", "/problems", payload, idempotency_key=key)
        if result.get("error"):
            raise RuntimeError(f"create problem: {result['error']}")
        return result["data"]

    def editor_versions(self, slug):
        result = self.request("GET", f"/problems/{slug}/editor")
        return result["data"]["sectionVersions"]

    def patch_editor(self, slug, payload, key):
        result = self.request("PATCH", f"/problems/{slug}/editor", payload,
                              idempotency_key=key)
        if result.get("error"):
            raise RuntimeError(f"patch editor: {result['error']}")
        return result["data"]

    def publish(self, slug, expected_revisions, reason, key):
        result = self.request("POST", f"/problems/{slug}/publish",
                              {"expectedRevisions": expected_revisions, "reason": reason},
                              idempotency_key=key)
        if result.get("error"):
            raise RuntimeError(f"publish: {result['error']}")
        return result["data"]


def revision_key(prefix, versions):
    return prefix + "-" + "-".join(str(versions[k]) for k in ("statement", "config", "testdata", "acl"))


def editor_write(client, slug, key_prefix, build_payload, attempts=3):
    """Run one editor mutation with optimistic-concurrency retries: the
    current revision is read, the payload built against it, and a 409
    revision_conflict (a concurrent edit) simply retries."""
    for attempt in range(attempts):
        version = client.editor_versions(slug)
        try:
            return client.patch_editor(slug, build_payload(version),
                                       key=revision_key(key_prefix, version))
        except RuntimeError as exc:
            if "revision_conflict" not in str(exc) or attempt == attempts - 1:
                raise
    raise RuntimeError("unreachable")


def editor_publish(client, slug, key_prefix, reason, attempts=3):
    """Publish the current editor revision, retrying on conflicts."""
    for attempt in range(attempts):
        version = client.editor_versions(slug)
        try:
            return client.publish(slug, version, reason, key=revision_key(key_prefix, version))
        except RuntimeError as exc:
            if "revision_conflict" not in str(exc) or attempt == attempts - 1:
                raise
    raise RuntimeError("unreachable")


# ---------------------------------------------------------------------------
# Conversion


def slugify(entry):
    """统一题号：tc + TopCoder statement id（如 tc18239）；题目名保留在
    title and the Info section's original-problem link."""
    return f"tc{entry['statement_id']}"


def difficulty_of(entry):
    """Integer rating, bigger = harder.  TopCoder convention:
    1 = Div2 1, 2 = Div2 2, 3 = Div2 3 (= Div1 1), 4 = Div1 2, 5 = Div1 3."""
    if entry["div1_level"]:
        return {"1": 3, "2": 4, "3": 5}[entry["div1_level"]]
    if entry["div2_level"]:
        return {"1": 1, "2": 2, "3": 3}[entry["div2_level"]]
    return 0


def display_difficulty(entry):
    """Div1 3 -> Div1 2 -> Div1 1 / Div2 3 -> Div2 2 -> Div2 1 (hard→easy)."""
    if entry["div1_level"]:
        return f"Div1 {entry['div1_level']}"
    if entry["div2_level"]:
        return f"Div2 {entry['div2_level']}"
    return "unrated"


def original_link(entry):
    """Where the imported statement came from."""
    if entry.get("bg_id"):
        return f"[{entry['name']}]({BGCODER_PRINT.format(entry['bg_id'])})"
    return f"[{entry['name']}]({ARCHIVE_STATEMENT.format(entry['statement_id'])})"


JUDGE_IO_SECTION = (
    "This problem is judged by a hidden C++ grader wrapped around your class:\n"
    "\n"
    "- **Input**: the method parameters in TopCoder notation, in signature\n"
    "  order.  Whitespace is free — parameters may sit on one line or one per\n"
    "  line, and list elements may wrap across lines, e.g.\n"
    '  `{"a",\n'
    '   "b"}`\n'
    "  reads exactly like `{\"a\",\"b\"}`.\n"
    "- **Output**: the return value in canonical TopCoder notation — strings\n"
    "  quoted and escaped, lists as `{a,b}` joined with single commas,\n"
    "  doubles with up to 10 significant digits.\n"
    "\n"
    "The standard library is already included; write only the solution class\n"
    "(the grader provides `main`)."
)


def build_sections(entry, parsed):
    """Custom-mode sections: Info / Statement / Definition / Judge I/O /
    Constraints (markdown blocks)."""
    info = [f"- Original problem: {original_link(entry)}"]
    if entry.get("round"):
        info.append(f"- Round: {entry['round']}")
    credits = []
    if entry.get("writer"):
        credits.append(f"Writer: {entry['writer']}")
    if entry.get("date"):
        credits.append(f"Date: {entry['date'][:10]}")
    if credits:
        info.append("- " + " · ".join(credits))
    level = display_difficulty(entry)
    if level != "unrated":
        info.append(f"- Difficulty: {level}")
    if entry["categories"]:
        info.append(f"- Categories: {', '.join(entry['categories'])}")
    if entry.get("grader_disabled_reason"):
        info.append(f"- Submission judging unavailable: {entry['grader_disabled_reason']}")
    if entry.get("statement_note"):
        info.append(f"- {entry['statement_note']}")
    sections = [{"type": "markdown", "title": "Info", "markdown": "\n".join(info)}]
    sections.append({"type": "markdown", "title": "Statement",
                     "markdown": html_to_markdown(parsed["statement"])})

    definition = parsed.get("definition") or {}
    def_lines = []
    for key in ("Class", "Method", "Parameters", "Returns", "Method signature"):
        if key in definition:
            value = re.sub(r"\s+", " ", definition[key]).strip().strip("`")
            def_lines.append(f"- **{key}**: `{value}`")
    sections.append({"type": "markdown", "title": "Definition", "markdown": "\n".join(def_lines)})
    if entry.get("_grader_enabled", True):
        sections.append({"type": "markdown", "title": "Judge I/O", "markdown": JUDGE_IO_SECTION})

    convention = []
    if parsed["notes"]:
        convention.append("### Notes\n")
        convention.extend(f"- {note}" for note in parsed["notes"])
    if parsed["constraints"]:
        if convention:
            convention.append("")
        convention.extend(f"- {constraint}" for constraint in parsed["constraints"])
    if convention:
        sections.append({"type": "markdown", "title": "Constraints",
                         "markdown": "\n".join(convention)})
    return sections


def canonical_output(case, ret_type):
    """The expected answer in the grader's canonical notation (raw text as
    the fallback when it does not parse as one value of the return type)."""
    return tc_grader.normalize_expected(case["expected"], ret_type) \
        or case["expected"].strip()


def sample_sections(examples, ret_type):
    """One sample section per example: verbatim input on the left, the
    canonical expected output the grader would print on the right."""
    sections = []
    for i, example in enumerate(examples, 1):
        sections.append({
            "type": "sample", "title": f"Example #{i}",
            "sample": {
                "input": "\n".join(example["input"]) + "\n",
                "output": canonical_output(example, ret_type) + "\n",
                **({"explanation": example["explanation"]} if example["explanation"] else {}),
            },
        })
    return sections


def build_branch(entry, parsed, samples, ret_type):
    """The single en-US content branch of the problem."""
    return {
        "branch": "Default",
        "language": "en-US",
        "title": problem_title(entry),
        "statementMode": "custom",
        "sections": build_sections(entry, parsed) + sample_sections(samples, ret_type),
    }


def problem_title(entry):
    """Display title: "Name (Round)"; roundless mirror entries drop the
    parenthetical instead of rendering "Name ()"."""
    if entry.get("round"):
        return f"{entry['name']} ({entry['round']})"
    return entry["name"]


def testdata_payload(cases, ret_type, file_assets=None):
    """Editor testdata module: one sum group over the full case set, each
    case's answer normalized to the grader's canonical output."""
    return {
        "subtaskMode": False,
        "groups": [{
            "name": "tests", "ordinal": 1, "scoringType": "sum", "score": 100,
            "cases": [{
                "type": "traditional",
                "input": ({"fileId": file_assets[i][0]} if file_assets else
                          {"text": "\n".join(case["input"]) + "\n"}),
                "expectedOutput": ({"fileId": file_assets[i][1]} if file_assets else
                                   {"text": canonical_output(case, ret_type) + "\n"}),
            } for i, case in enumerate(cases)],
        }],
    }


def requires_file_assets(cases, ret_type):
    """Select UUID assets for large JSON or blank text assets rejected inline."""
    if any(not "\n".join(case["input"]).strip()
           or not canonical_output(case, ret_type).strip() for case in cases):
        return True
    payload = {"testdata": testdata_payload(cases, ret_type)}
    return len(json.dumps(payload).encode("utf-8")) > 1500 * 1024


def testdata_cases(entry, parsed, system_tests=None):
    """Judge every published system case and every statement example.

    Keep every source case, including exact or conflicting duplicates. Keep
    examples first for stable numbering and useful failure output.
    """
    examples = list(parsed["examples"])
    system_tests = (fetch_system_tests(entry) if system_tests is None else system_tests) or []
    entry["_system_test_count"] = len(system_tests)
    cases = examples + system_tests
    return cases


# ---------------------------------------------------------------------------
# Import


def import_problem(client, entry, bank_id, force=False, existing=None, dry_run=False):
    """Parse and import (or, with force + existing state, refresh in place)
    one problem.  The slug is deterministic: tc<statement_id>."""
    parsed = entry["_parsed"]
    statement_id = entry["statement_id"]
    slug = slugify(entry)
    definition = parsed.get("definition") or {}
    signature = tc_grader.parse_signature(definition.get("Method signature", ""))
    grader_enabled = bool(definition.get("Class") and signature)
    if not grader_enabled:
        entry["grader_disabled_reason"] = "the mirror does not provide a supported class and method signature"
    elif not parsed["examples"]:
        entry["statement_note"] = "Machine-readable examples were not available; source statement text is retained."
    entry["_grader_enabled"] = grader_enabled
    ret_type = signature[0] if signature else None
    samples = list(parsed["examples"])
    system_tests = fetch_system_tests(entry)
    cases = testdata_cases(entry, parsed, system_tests)
    if not cases:
        entry["_grader_enabled"] = False
        entry["grader_disabled_reason"] = "the mirror exposes neither machine-readable examples nor system tests"
    create_bytes = len(json.dumps(create_payload(entry, bank_id, slug, parsed, samples, ret_type)).encode("utf-8"))
    if dry_run:
        return {"slug": slug, "status": "dry-run", "examples": len(parsed["examples"]),
                "samples": len(samples), "tests": len(cases),
                "systemTests": entry.get("_system_test_count", 0),
                "graderEnabled": entry.get("_grader_enabled", False),
                "problemCreateBytes": create_bytes,
                "testdataStorage": "uuid-files" if requires_file_assets(cases, ret_type) else "inline"}
    if create_bytes > 2 * 1024 * 1024:
        raise RuntimeError(f"problem statement/config payload is {create_bytes} bytes; API limit is 2097152")

    if force and existing:
        return refresh_problem(client, entry, slug, parsed, samples, cases,
                               ret_type, existing)
    return create_problem(client, entry, bank_id, slug, parsed, samples, cases,
                          ret_type, existing=existing)


def create_payload(entry, bank_id, slug, parsed, samples, ret_type):
    return {
        "bankId": bank_id,
        "slug": slug,
        "typeCode": "traditional",
        "typeConfig": (tc_grader.build_grader_wrap(parsed) or {}) if entry.get("_grader_enabled", True) else {},
        "branches": [build_branch(entry, parsed, samples, ret_type)],
        "tags": entry["categories"][:MAX_TAGS],
        "difficulty": difficulty_of(entry),
        "languages": tc_grader.build_languages(parsed) if entry.get("_grader_enabled", True) else [],
        "grants": [{"subjectKind": "sitewide",
                    "permission": "view", "effect": "allow",
                    "reason": "TopCoder problems are visible site-wide"}],
        "reason": f"TopCoder import ({problem_title(entry)}, {entry['statement_id']})",
    }


def create_problem(client, entry, bank_id, slug, parsed, samples, cases, ret_type,
                   existing=None):
    statement_id = entry["statement_id"]
    try:
        client.create_problem(create_payload(entry, bank_id, slug, parsed, samples, ret_type),
                              key=f"tc-create-{statement_id}")
    except RuntimeError as exc:
        if "HTTP 409" not in str(exc):
            raise
        # The problem already exists server-side (a previous run was
        # interrupted before it could record the state file): refresh it
        # in place instead of failing the batch.
        outcome = refresh_problem(client, entry, slug, parsed, samples, cases,
                                  ret_type, existing)
        outcome["status"] = "updated"
        return outcome
    publish_full_testdata(client, slug, entry, cases, ret_type)
    return {"slug": slug, "status": "imported",
            "examples": len(parsed["examples"]), "samples": len(samples),
            "tests": len(cases), "systemTests": entry.get("_system_test_count", 0),
            "graderEnabled": entry.get("_grader_enabled", False)}


def refresh_problem(client, entry, slug, parsed, samples, cases, ret_type, existing):
    """--force path: refresh the grader, statement sections, tags/difficulty
    and the full test-data set on the existing problem (new editor
    revisions; history is preserved).  Falls back to create when the server
    no longer knows the problem (e.g. the database was rebuilt)."""
    statement_id = entry["statement_id"]
    reason = f"TopCoder re-import ({problem_title(entry)}, {statement_id})"

    def build(version):
        return {
            "expectedRevisions": version,
            "reason": reason,
            "typeConfig": (tc_grader.build_grader_wrap(parsed) or {}) if entry.get("_grader_enabled", True) else {},
            "branches": [build_branch(entry, parsed, samples, ret_type)],
            "metadata": {"tags": entry["categories"][:MAX_TAGS],
                         "difficulty": difficulty_of(entry),
                         "languages": tc_grader.build_languages(parsed) if entry.get("_grader_enabled", True) else []},
        }

    try:
        editor_write(client, slug, f"tc-refresh-{statement_id}", build)
    except RuntimeError as exc:
        if "HTTP 404" not in str(exc):
            raise
        # Server lost the problem: recreate from scratch.
        outcome = create_problem(client, entry, bank_id_from_state(existing), slug,
                                 parsed, samples, cases, ret_type)
        outcome["status"] = "recreated"
        return outcome
    write_testdata(client, slug, entry, cases, ret_type)
    ensure_sitewide_view(client, slug)
    editor_publish(client, slug, f"tc-publish-{statement_id}",
                   f"TopCoder re-import ({slug})")
    return {"slug": slug, "status": "updated",
            "examples": len(parsed["examples"]), "samples": len(samples),
            "tests": len(cases), "systemTests": entry.get("_system_test_count", 0)}


def write_testdata(client, slug, entry, cases, ret_type):
    """Write the full case set into the editor's testdata module."""
    statement_id = entry["statement_id"]
    reason = f"TopCoder import testdata ({statement_id}, {len(cases)} cases)"
    inline = testdata_payload(cases, ret_type)
    file_assets = None
    # Leave headroom for PATCH metadata and JSON envelope under the API's
    # 2 MiB body cap. Use UUID-backed testdata objects for large corpora.
    if requires_file_assets(cases, ret_type):
        file_assets = []
        for i, case in enumerate(cases, 1):
            input_text = "\n".join(case["input"]) + "\n"
            output_text = canonical_output(case, ret_type) + "\n"
            input_id = client.upload_testdata(slug, f"tc-{statement_id}-{i}.in", input_text)
            output_id = client.upload_testdata(slug, f"tc-{statement_id}-{i}.out", output_text)
            file_assets.append((input_id, output_id))
    payload = testdata_payload(cases, ret_type, file_assets)
    editor_write(client, slug, f"tc-testdata-{statement_id}",
                 lambda v: {"expectedRevisions": v, "reason": reason, "testdata": payload})


def publish_full_testdata(client, slug, entry, cases, ret_type):
    """Fresh problems: stage the testdata draft, then publish everything."""
    write_testdata(client, slug, entry, cases, ret_type)
    editor_publish(client, slug, f"tc-publish-{entry['statement_id']}",
                   f"TopCoder import ({slug})")


def bank_id_from_state(existing):
    bank_id = existing.get("bankId") if isinstance(existing, dict) else None
    if not bank_id:
        raise RuntimeError("recreate requires bankId in the state entry")
    return bank_id


def save_import_state(path, state):
    """Atomically write the TopCoder-only resume file with owner-only mode."""
    target = pathlib.Path(path).resolve()
    target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    fd, temp_name = tempfile.mkstemp(prefix=".topcoder-state-", dir=target.parent)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as stream:
            json.dump(state, stream, ensure_ascii=False, indent=1)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temp_name, target)
    finally:
        try:
            os.unlink(temp_name)
        except FileNotFoundError:
            pass


def ensure_sitewide_view(client, slug):
    """Add the required sitewide View grant to an existing imported problem."""
    acl = client.request("GET", f"/problems/{slug}/acl").get("data", {})
    grants = acl.get("items", [])
    if any(g.get("subjectKind") == "sitewide"
           and g.get("permission") == "view" and g.get("effect") == "allow"
           and (not g.get("expiresAt") or g["expiresAt"] > time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()))
           for g in grants):
        return
    revision = acl.get("revision", 0)
    client.request("POST", f"/problems/{slug}/acl", {
        "expectedRevision": revision,
        "subjects": [{"kind": "sitewide"}],
        "permissions": ["view"], "effect": "allow",
        "reason": "TopCoder import sitewide visibility",
    })


def ensure_topcoder_bank(client, slug="topcoder", display_name="TopCoder"):
    """Create (or reuse) the TopCoder problem bank; imported problems land
    there instead of the default main bank."""
    result = client.request("GET", "/problems/catalog/banks")
    for bank in result.get("data", {}).get("items", []):
        if bank.get("slug") == slug:
            return bank["id"]
    created = client.request("POST", "/admin/problem-banks", {
        "slug": slug, "displayName": display_name,
        "kind": "local", "adapter": "builtin",
    })
    if created.get("error"):
        raise RuntimeError(f"create problem bank: {created['error']}")
    print(f"created problem bank {display_name!r} ({created['data']['id']})")
    return created["data"]["id"]


def preflight(client):
    """Fail fast when the backend is unreachable or broken."""
    try:
        client.request("GET", "/problems/catalog/types")
    except RuntimeError as exc:
        raise SystemExit(f"preflight failed: {exc}")
    print("preflight ok")


def resolve_entry(entry):
    """Fetch + parse the source page for entries that don't carry _parsed
    yet (in place).  bgcoder placeholders learn their archive pm id, name
    and metadata here; returns None when the mirror has no such problem."""
    if "_parsed" in entry:
        return entry
    raw = http_get(BGCODER_PRINT.format(entry["bg_id"]), ua=BROWSER_UA).decode("utf-8", "replace")
    full = parse_bgcoder(raw, entry["bg_id"])
    if full is None:
        return None
    entry.update(full)
    return entry


def main():
    parser = argparse.ArgumentParser(description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--base", default="http://127.0.0.1:8080")
    parser.add_argument("--email", required=False)
    parser.add_argument("--password", required=False)
    parser.add_argument("--token-file", help="read an API bearer token from a file with mode 0600")
    parser.add_argument("--cache-dir", default="~/.cache/hsoj/topcoder",
                        help="private source-page cache reused by preflight and import")
    parser.add_argument("--limit", type=int, default=0, help="max problems to process (0 = all)")
    parser.add_argument("--only", help="comma-separated Bgcoder print page IDs (1..6471) for a bounded pilot")
    parser.add_argument("--state", default="topcoder-import-state.json",
                        help="TopCoder-only resume file (never use import-state.json)")
    parser.add_argument("--dry-run", action="store_true",
                help="parse selected entries and count only; does not write API or resume state (sources are cached)")
    parser.add_argument("--preflight", action="store_true",
                        help="scan the complete corpus and report source/test coverage without API or resume-state writes")
    parser.add_argument("--concurrency", type=int, default=4,
                        help="parallel import workers")
    parser.add_argument("--sleep", type=float, default=0.2,
                        help="seconds a worker pauses after each problem")
    parser.add_argument("--force", action="store_true",
                        help="overwrite previously imported problems instead of skipping them")
    parser.add_argument("--selftest", action="store_true",
                        help="run the offline grader/normalizer checks and exit")
    args = parser.parse_args()

    if args.state.rsplit("/", 1)[-1] == "import-state.json":
        parser.error("--state must use a TopCoder-specific filename; import-state.json is reserved")

    if args.selftest:
        return 1 if tc_grader.selftest() else 0
    global SOURCE_CACHE_DIR
    SOURCE_CACHE_DIR = os.path.expanduser(args.cache_dir)
    pathlib.Path(SOURCE_CACHE_DIR).mkdir(mode=0o700, parents=True, exist_ok=True)
    pathlib.Path(SOURCE_CACHE_DIR).chmod(0o700)

    access_token = os.environ.get("HSOJ_IMPORT_ACCESS_TOKEN", "").strip()
    if args.token_file:
        token_path = pathlib.Path(args.token_file)
        if os.name == "posix" and token_path.stat().st_mode & 0o077:
            parser.error("--token-file must have permissions 0600 (no group/other access)")
        access_token = token_path.read_text(encoding="utf-8").strip()
    args.email = args.email or os.environ.get("HSOJ_IMPORT_EMAIL")
    args.password = args.password or os.environ.get("HSOJ_IMPORT_PASSWORD")
    if not (args.dry_run or args.preflight) and not (access_token or (args.email and args.password)):
        parser.error("set HSOJ_IMPORT_ACCESS_TOKEN or --token-file, or provide HSOJ_IMPORT_EMAIL and HSOJ_IMPORT_PASSWORD")

    entries = list(parse_bgcoder_index(
        http_get(BGCODER_HOME, timeout=60, ua=BROWSER_UA).decode("utf-8", "replace")))
    print(f"bgcoder mirror ids parsed: {len(entries)}")

    state = {"imported": {}}
    if not args.dry_run and not args.preflight:
        try:
            with open(args.state, encoding="utf-8") as stream:
                state = json.load(stream)
        except FileNotFoundError:
            pass
        if not isinstance(state, dict) or not isinstance(state.get("imported"), dict):
            raise SystemExit(f"invalid TopCoder state file: {args.state}")

    # Task list: pre-skip imported problems (statement ids are only known
    # after fetching the print page, so their skip check runs inside the
    # worker).  Cap by --limit.
    tasks = entries
    if args.only:
        try:
            only_ids = {int(value.strip()) for value in args.only.split(",") if value.strip()}
        except ValueError:
            parser.error("--only expects comma-separated numeric Bgcoder print IDs")
        unknown_ids = only_ids.difference({entry["bg_id"] for entry in entries})
        if not only_ids or unknown_ids:
            parser.error(f"--only contains IDs absent from the current Bgcoder index: {sorted(unknown_ids)}")
        tasks = [entry for entry in entries if entry["bg_id"] in only_ids]
    if args.limit and not args.preflight:
        tasks = tasks[:args.limit]
    # Resolve all selected statement IDs before the API phase. This makes
    # duplicate PM IDs deterministic and avoids creating the bank before the
    # source inventory is known.
    resolved_tasks = []
    seen_slugs = {}
    for entry in tasks:
        try:
            resolved = resolve_entry(entry)
            if resolved is None:
                entry["_source_error"] = "mirror has no such problem page"
            else:
                slug = slugify(resolved)
                first = seen_slugs.get(slug)
                if first is not None:
                    entry["_source_error"] = f"duplicate archive statement id {slug} also used by Bgcoder id {first}"
                    print(f"WARNING: duplicate slug {slug} at Bgcoder id {entry['bg_id']} (first id {first})", file=sys.stderr)
                else:
                    seen_slugs[slug] = entry["bg_id"]
        except Exception as exc:  # noqa: BLE001 - report source gaps, continue other tasks
            entry["_source_error"] = str(exc)
        resolved_tasks.append(entry)
    tasks = resolved_tasks
    print(f"source pages resolved: {len(tasks) - sum(bool(e.get('_source_error')) for e in tasks)}; "
          f"source gaps/collisions: {sum(bool(e.get('_source_error')) for e in tasks)}")
    client = None
    bank_id = None
    if not args.dry_run and not args.preflight:
        client = HsOJClient(args.base, token="")
        if access_token:
            client.token = access_token
        else:
            client.login(args.email, args.password)
        preflight(client)
        bank_id = ensure_topcoder_bank(client)
    print(f"tasks: {len(tasks)} (force={args.force}, dry-run={args.dry_run},"
          f" concurrency={args.concurrency})")

    lock = threading.Lock()
    counters = {"ok": 0, "failed": 0, "skipped": 0, "done": 0,
                "examples": 0, "systemTests": 0, "tests": 0, "graderDisabled": 0}

    def worker(entry):
        try:
            if entry.get("_source_error"):
                outcome = {"slug": f"bg{entry['bg_id']}", "status": "failed",
                           "reason": entry["_source_error"]}
            else:
                existing = state["imported"].get(entry["statement_id"])
                if existing and not args.force:
                    outcome = {"slug": slugify(entry), "status": "skipped",
                               "reason": "already imported"}
                else:
                    outcome = import_problem(client, entry, bank_id,
                                             force=args.force, existing=existing,
                                             dry_run=(args.dry_run or args.preflight))
            key = entry.get("statement_id") or f"bg{entry['bg_id']}"
            with lock:
                counters["done"] += 1
                seq = counters["done"]
                counters["examples"] += outcome.get("examples", 0)
                counters["systemTests"] += outcome.get("systemTests", 0)
                counters["tests"] += outcome.get("tests", 0)
                if outcome.get("graderEnabled") is False:
                    counters["graderDisabled"] += 1
                print(f"[{seq}] {entry.get('name', '?')} ({entry.get('round', '') or 'no round'}): {outcome}")
                if outcome["status"] == "dry-run":
                    # Never persisted: a dry pass must not mark problems as
                    # imported for the real run that follows.
                    counters["ok"] += 1
                elif outcome["status"] in ("imported", "updated", "recreated"):
                    counters["ok"] += 1
                    outcome["bankId"] = bank_id
                    state["imported"][key] = outcome
                    json.dump(state, open(args.state, "w", encoding="utf-8"),
                              ensure_ascii=False, indent=1)
                elif outcome["status"] == "skipped" and outcome.get("reason") == "already imported":
                    counters["skipped"] += 1
                else:
                    # Missing pages, malformed statements and unsupported
                    # signatures are actionable corpus gaps, never successful
                    # skips. Leave them out of resume state so a repaired
                    # source can be retried on the next run.
                    counters["failed"] += 1
                if (outcome["status"] in ("imported", "updated", "recreated")
                        and not args.dry_run and not args.preflight):
                    # Protect concurrent workers from lost updates and avoid
                    # leaving a truncated file if the process exits mid-write.
                    state["imported"][key] = outcome
                    save_import_state(args.state, state)
        except Exception as exc:  # noqa: BLE001 - keep the batch alive
            with lock:
                counters["done"] += 1
                counters["failed"] += 1
                print(f"[!] {entry.get('name', '?')} (id {entry.get('statement_id') or entry.get('bg_id')}) FAILED: {exc}",
                      file=sys.stderr)
        finally:
            if args.sleep > 0:
                time.sleep(args.sleep)

    with ThreadPoolExecutor(max_workers=max(1, args.concurrency)) as pool:
        for _ in pool.map(worker, tasks):
            pass

    print(f"done: imported={counters['ok']} already-imported={counters['skipped']} "
          f"unresolved={counters['failed']} examples={counters['examples']} "
          f"system-tests={counters['systemTests']} judge-cases={counters['tests']} "
          f"statement-only-or-no-grader={counters['graderDisabled']}")
    return 1 if counters["failed"] else 0


if __name__ == "__main__":
    sys.exit(main())
