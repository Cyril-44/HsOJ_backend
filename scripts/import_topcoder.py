#!/usr/bin/env python3
"""TopCoder SRM problem importer for HsOJ.

Two sources (--source, default bgcoder):
  * bgcoder  — https://topcoder.bgcoder.com mirror: every statement from
    SRM/TCO/TCCC 2001-2024 as print.php?id=N (N = 1..6471).  The print
    pages lay out ALL examples with explanations, so samples = the full
    example set (no curated selection).  Test data = the problem's full
    SRM system tests from /tests/{pm}.html when the mirror lists them
    (~80% of the set; early-era problems fall back to the examples).
    The original archive pm id is recovered from each page's print-meta,
    keeping slugs (tc<pm>) identical to archive-source imports.
  * archive  — https://archive.topcoder.com/ProblemArchive listing +
    ProblemStatement pages (currently offline: the site redirects to the
    marketing site).  Samples use the curated rule: first min(n/2, 5)
    plus every explained example; test data = the full example set
    (the archive exposed no system tests).

Both import into HsOJ as traditional problems: custom statement sections,
the full example set as test data, a generated grader in the user-code
prepend area (never shown to users), C++ starter templates, and TopCoder
categories as tags.  Problems land in the script-created TopCoder bank.

Usage:
  python3 scripts/import_topcoder.py --base http://127.0.0.1:8080 \
      --email admin@example.com --password ... [--source bgcoder] \
      [--limit 100] [--concurrency 4] [--sleep 0.2] [--force] \
      [--state import-state.json]

Resumable via the state file (keyed by archive statement id): by default
already-imported problems are skipped; with --force they are refreshed
in place (statement sections, tags/difficulty and the full test-data
set are republished as new revisions; history is preserved, and a
problem the server no longer knows is recreated).  --concurrency N
runs N import workers in parallel; --sleep throttles each worker
between problems (defaults are gentler for the community mirror).
Only the current API/database contract is supported.
"""

import argparse
import html
import tc_grader
import json
import re
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor

sys.path.insert(0, __file__.rsplit("/", 1)[0] if "/" in __file__ else ".")

BASE = "https://archive.topcoder.com"
ARCHIVE_URL = BASE + "/ProblemArchive"
STATEMENT_URL = BASE + "/ProblemStatement/pm/{}"
# Community mirror with full statements (print.php?id=N, N = 1..6471);
# used since archive.topcoder.com went dark (redirects to the marketing
# site since 2026-09).  Each print page carries the original archive pm id
# in its print-meta block, so imported slugs (tc<pm>) stay identical to the
# archive-source ones.
BGCODER_BASE = "https://topcoder.bgcoder.com"
BGCODER_HOME = BGCODER_BASE + "/"
BGCODER_PRINT = BGCODER_BASE + "/print.php?id={}"
# Full SRM system tests per problem, keyed by the archive pm id; only
# problems whose tests the archive published have a page (early-era
# problems 404 and fall back to the statement examples as test data).
BGCODER_TESTS = BGCODER_BASE + "/tests/{}.html"
BROWSER_UA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36"
DIFFICULTY_BY_LEVEL = {
    ("1", "1"): "hard", ("1", "2"): "medium", ("1", "3"): "hard",
    ("2", "1"): "easy", ("2", "2"): "easy", ("2", "3"): "medium",
}


def http_get(url, timeout=30, retries=3, ua="hsoj-importer/1.0"):
    last = None
    for attempt in range(retries):
        try:
            req = urllib.request.Request(url, headers={"User-Agent": ua})
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                return resp.read()
        except Exception as exc:  # noqa: BLE001 - retry any transport error
            last = exc
            time.sleep(1.5 * (attempt + 1))
    raise RuntimeError(f"GET {url} failed after {retries} attempts: {last}")


def strip_tags(fragment):
    text = re.sub(r"<[^>]+>", "\n", fragment)
    text = html.unescape(text)
    lines = [line.strip() for line in text.split("\n")]
    return [line for line in lines if line]


# ---------------------------------------------------------------------------
# Archive listing


def parse_archive(data):
    """Yield one dict per archive row."""
    rows = re.findall(r"<tr><td class=\"text-start[^>]*>.*?</tr>", data, re.S)
    for row in rows:
        cells = re.findall(r"<td.*?</td>", row, re.S)
        if len(cells) < 9:
            continue
        cell_text = []
        cell_hrefs = []
        for cell in cells:
            cell_text.append(re.sub(r"\s+", " ", html.unescape(re.sub(r"<[^>]+>", " ", cell))).strip())
            hrefs = re.findall(r"href=\"([^\"]+)\"", cell)
            cell_hrefs.append(hrefs[0] if hrefs else "")
        statement = re.search(r"/ProblemStatement/pm/(\d+)", cell_hrefs[0] or "")
        if not statement:
            continue
        round_id = re.search(r"/RoundOverview/rd/(\d+)", cell_hrefs[1] or "")
        yield {
            "statement_id": statement.group(1),
            "round_id": round_id.group(1) if round_id else "",
            "name": cell_text[0],
            "round": cell_text[1],
            "date": cell_text[2],
            "writer": cell_text[3],
            "categories": [c.strip() for c in cell_text[4].split(",") if c.strip()],
            "div1_level": cell_text[5],
            "div1_rate": cell_text[6],
            "div2_level": cell_text[7],
            "div2_rate": cell_text[8],
        }


# ---------------------------------------------------------------------------
# bgcoder.com mirror (full-statement source)


def parse_bgcoder_index(data):
    """Homepage id-list: one placeholder entry per print.php?id=N link."""
    ids = sorted({int(m) for m in re.findall(r'print\.php\?id=(\d+)', data)})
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
    """Parse one print.php page into the archive-entry shape (keyed by the
    original archive pm id) plus the parsed statement fields under _parsed."""
    title = re.search(r"<title>(.*?)</title>", data, re.S)
    if not title or "Problem not found" in title.group(0):
        return None
    parsed = parse_statement(data)
    parsed["statement"] = clean_bgcoder_statement(parsed["statement"])

    # print-meta dl: date / original pm+rd urls / writer / categories.
    # Scoped to the print-meta block — the Definition dl above it pairs
    # dt without dd ((be sure your method is public)) which would
    # mis-pair across sections otherwise.
    meta = {}
    if m := re.search(r'<dl class="print-meta">(.*?)</dl>', data, re.S):
        meta = dict(re.findall(r"<dt>(.*?)</dt>\s*<dd>(.*?)</dd>", m.group(1), re.S))
        meta = {re.sub(r"<[^>]+>", "", k).strip(): re.sub(r"<[^>]+>", "", v).strip()
                for k, v in meta.items()}
    statement_id = ""
    round_id = ""
    if url := meta.get("Problem url", ""):
        if m := re.search(r"/pm/(\d+)", url):
            statement_id = m.group(1)
    if url := meta.get("Problem stats url", ""):
        if m := re.search(r"/rd/(\d+)/pm/", url):
            round_id = m.group(1)
    if not statement_id:
        # No archive link on the page: fall back to the mirror id so the
        # slug is still deterministic (tc + bg id).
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
    entry = {
        "bg_id": bg_id,
        "statement_id": statement_id,
        "round_id": round_id,
        "name": name,
        "round": round_name,
        "date": meta.get("Date", ""),
        "writer": meta.get("Writer", ""),
        "categories": categories,
        "div1_level": div1_level,
        "div1_rate": "",
        "div2_level": div2_level,
        "div2_rate": "",
        "_parsed": parsed,
    }
    return entry


def fetch_system_tests(entry):
    """All SRM system-test cases when the mirror lists them for this
    problem; None otherwise (early-era problems have no tests page — the
    archive never published their tests).  Same <li><div> layout as
    statement examples, legacy table layout as fallback."""
    if "bg_id" not in entry or entry["statement_id"].startswith("b"):
        return None  # archive source / mirror-fallback id: no tests page
    try:
        # retries=1: a missing page 404s immediately instead of backing off
        raw = http_get(BGCODER_TESTS.format(entry["statement_id"]), timeout=60,
                       retries=1, ua=BROWSER_UA).decode("utf-8", "replace")
    except Exception:  # noqa: BLE001 - no tests page is a normal outcome
        return None
    fragment = re.search(r"<h3[^>]*>.*?</h3>(.*)", raw, re.S)
    if not fragment:
        return None
    cases = parse_examples(fragment.group(1)) or parse_examples_legacy(fragment.group(1))
    cases = [case for case in cases if case["input"] and case["expected"] != ""]
    return cases or None


# ---------------------------------------------------------------------------
# Statement parsing


def parse_statement(data):
    """Extract structured content from one ProblemStatement page."""
    body = re.sub(r"<script.*?</script>", "", data, flags=re.S)

    # Section boundaries.
    def section(name, nxt):
        match = re.search(r"<h3>\s*" + name + r".*?</h3>(.*?)(?=<h3>\s*" + nxt + ")",
                          body, re.S | re.I)
        return match.group(1) if match else ""

    statement_html = section("Problem Statement", "Definition")
    definition_html = section("Definition", "Notes|Constraints")
    notes_html = section("Notes", "Constraints")
    constraints_html = section("Constraints", "Examples")
    examples_html = re.search(
        r"<h3>\s*Examples.*?</h3>(.*?)(?=<h3>|$)", body, re.S | re.I)

    result = {
        "statement": html_to_markdown(statement_html),
        "definition": parse_definition(definition_html),
        "notes": parse_list_section(notes_html),
        "constraints": parse_list_section(constraints_html),
        "examples": (parse_examples(examples_html.group(1) if examples_html else "")
                     or parse_examples_legacy(examples_html.group(1) if examples_html else "")),
        "images": collect_images(statement_html),
    }
    return result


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
    pairs = re.findall(r"<dt>(.*?)</dt>\s*<dd>(.*?)</dd>", html_fragment, re.S)
    if not pairs:
        pairs = re.findall(r'<td[^>]*>([A-Za-z][A-Za-z ]*?:)\s*</td>\s*<td[^>]*>(.*?)</td>',
                           html_fragment, re.S)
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


def collect_images(html_fragment):
    """Content images with community-host fallbacks (archive strips them)."""
    images = []
    for src in re.findall(r"<img[^>]+src=\"([^\"]+)\"", html_fragment):
        if "/_next/" in src or "favicon" in src:
            continue
        if src.startswith("http"):
            images.append(src)
            continue
        parsed = urllib.parse.urlparse(BASE)
        images.append(f"{parsed.scheme}://{parsed.netloc}{src}")
    return images


# ---------------------------------------------------------------------------
# HsOJ API client


class HsOJClient:
    def __init__(self, base, token):
        self.base = base.rstrip("/")
        self.token = token

    def request(self, method, path, payload=None, idempotency_key=None):
        data = json.dumps(payload).encode() if payload is not None else None
        req = urllib.request.Request(self.base + path, data=data, method=method)
        req.add_header("Authorization", "Bearer " + self.token)
        req.add_header("Content-Type", "application/json")
        if idempotency_key:
            req.add_header("Idempotency-Key", idempotency_key)
        try:
            with urllib.request.urlopen(req, timeout=60) as resp:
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
            hint = ""
            if code.startswith("recaptcha"):
                hint = (" — the server enforces reCAPTCHA on this route; "
                        "temporarily disable it (recaptcha.enabled=false or "
                        "RECAPTCHA_ENABLED=false) and restart the API for the import")
            raise RuntimeError(
                f"{method} {path} -> HTTP {exc.code} [{code or 'no-code'}]: {message}{hint}"
            ) from None
        return json.loads(body) if body else {}

    def login(self, email, password):
        result = self.request("POST", "/auth/login", {"email": email, "password": password})
        self.token = result["data"]["accessToken"]
        return self.token

    def create_problem(self, payload, key):
        result = self.request("POST", "/problems", payload, idempotency_key=key)
        if result.get("error"):
            raise RuntimeError(f"create problem: {result['error']}")
        return result["data"]

    def patch_meta(self, slug, payload, key):
        result = self.request("PATCH", f"/problems/{slug}/meta", payload, idempotency_key=key)
        if result.get("error"):
            raise RuntimeError(f"patch meta: {result['error']}")
        return result["data"]

    def upload_testdata(self, slug, content, content_type="text/plain"):
        result = self.request("POST", "/files", {
            "category": "testdata", "problemSlug": slug,
            "contentType": content_type, "content": content,
        })
        if result.get("error"):
            raise RuntimeError(f"upload: {result['error']}")
        return result["data"]["id"]

    def publish_testdata(self, slug, draft, key):
        result = self.request("POST", f"/problems/{slug}/testdata/publish", draft,
                              idempotency_key=key)
        if result.get("error"):
            raise RuntimeError(f"publish testdata: {result['error']}")
        return result["data"]

    def publish_revision(self, slug, revision_id, reason, key):
        result = self.request("POST", f"/problems/{slug}/publish",
                              {"revisionId": revision_id, "reason": reason},
                              idempotency_key=key)
        if result.get("error"):
            raise RuntimeError(f"publish revision: {result['error']}")
        return result["data"]


# ---------------------------------------------------------------------------
# Conversion


def slugify(name, round_name, statement_id):
    """统一题号：tc + TopCoder statement id（如 tc18239）；题目名保留在
    title and the Info section's original-problem link."""
    return f"tc{statement_id}"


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


def build_sections(problem, parsed):
    """Custom-mode sections: Info / Statement / Definition / Constraints
    (markdown blocks)."""
    base = "https://archive.topcoder.com"
    info = [f"- Original problem: [{problem['name']}]({base}/ProblemStatement/pm/{problem['statement_id']})"]
    if problem.get("round"):
        if problem.get("round_id"):
            info.append(f"- Round: [{problem['round']}]({base}/RoundOverview/rd/{problem['round_id']})"
                        f" · [Statistics]({base}/ProblemDetail/rd/{problem['round_id']}/pm/{problem['statement_id']})")
        else:
            info.append(f"- Round: {problem['round']}")
    credits = []
    if problem.get("writer"):
        credits.append(f"Writer: {problem['writer']}")
    if problem.get("date"):
        credits.append(f"Date: {problem['date'][:10]}")
    if credits:
        info.append("- " + " · ".join(credits))
    level = display_difficulty(problem)
    if level != "unrated":
        info.append(f"- Difficulty: {level}")
    if problem["categories"]:
        info.append(f"- Categories: {', '.join(problem['categories'])}")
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

    convention = []
    if parsed["notes"]:
        convention.append("### Notes\n")
        convention.extend(f"- {note}" for note in parsed["notes"])
    if parsed["constraints"]:
        if convention:
            convention.append("")
        convention.extend(f"- {constraint}" for constraint in parsed["constraints"])
    if convention:
        sections.append({"type": "markdown", "title": "Constraints", "markdown": "\n".join(convention)})
    return sections


def sample_sections(examples):
    """One existing-template sample section per selected example."""
    sections = []
    for i, example in enumerate(examples, 1):
        sections.append({
            "type": "sample", "title": f"Sample #{i}",
            "sample": {
                "input": "\n".join(example["input"]) + "\n",
                "output": example["expected"] + "\n",
                **({"explanation": example["explanation"]} if example["explanation"] else {}),
            },
        })
    return sections


def problem_title(entry):
    """Display title: "Name (Round)"; roundless mirror entries drop the
    parenthetical instead of rendering "Name ()"."""
    if entry.get("round"):
        return f"{entry['name']} ({entry['round']})"
    return entry["name"]


def sample_selection(examples):
    """First min(n/2, 5), extended with every example carrying an explanation."""
    sample_count = min(len(examples) // 2, 5)
    selected, seen = [], set()
    for i, example in enumerate(examples):
        if i < sample_count or example["explanation"]:
            if i not in seen:
                seen.add(i)
                selected.append(example)
    return selected


def build_draft(cases, file_ids, tag, expected_version):
    """Test-data publish payload carrying the given case set; file_ids is
    keyed "{statement_id}-{tag}{n}" (tag: st = system tests, ex = examples)."""
    statement_id = file_ids["statement_id"]
    out = []
    for i in range(1, len(cases) + 1):
        entry = file_ids.get(f"{statement_id}-{tag}{i}")
        if entry is None:
            continue
        out.append({
            "type": "traditional", "weight": 1,
            "input": {"fileId": entry["input"]},
            "expectedOutput": {"fileId": entry["answer"]},
        })
    reason = ("TopCoder import: full system-test set as test data" if tag == "st"
              else "TopCoder import: full example set as test data")
    return {
        "expectedVersion": expected_version,
        "typeCode": "traditional", "subtaskMode": False,
        "groups": [{"name": "samples", "scoringType": "sum",
                    "scoreWeight": 100, "cases": out}],
        "reason": reason,
    }


# ---------------------------------------------------------------------------
# Main


def resolve_entry(entry):
    """Fetch + parse the source page for entries that don't carry _parsed
    yet (in place).  bgcoder placeholders learn their archive pm id, name
    and metadata here; returns None when the mirror has no such problem."""
    if "_parsed" in entry:
        return entry
    if "bg_id" in entry:
        bg_id = entry["bg_id"]
        raw = http_get(BGCODER_PRINT.format(bg_id), ua=BROWSER_UA).decode("utf-8", "replace")
        full = parse_bgcoder(raw, bg_id)
        if full is None:
            return None
        entry.update(full)
        return entry
    raw = http_get(STATEMENT_URL.format(entry["statement_id"])).decode("utf-8", "replace")
    entry["_parsed"] = parse_statement(raw)
    return entry


def import_problem(client, entry, bank_id, force=False, existing=None, dry_run=False):
    """Fetch, parse and import (or, with force + existing state, overwrite)
    one problem.  The slug is deterministic: tc<statement_id>.  Archive
    entries carry only metadata, so the statement page is fetched here;
    bgcoder entries arrive fully parsed (the print page has everything)."""
    if resolve_entry(entry) is None:
        return {"slug": f"bg{entry['bg_id']}", "status": "skipped",
                "reason": "mirror has no such problem"}
    parsed = entry["_parsed"]
    statement_id = entry["statement_id"]
    slug = slugify(entry["name"], entry["round"], statement_id)
    if not parsed["definition"].get("Class") or not parsed["examples"]:
        return {"slug": slug, "status": "skipped",
                "reason": "missing class definition or examples"}

    # Statement samples: the bgcoder mirror lays out every example with its
    # explanation, so samples = all of them; archive pages keep the curated
    # rule (first min(n/2, 5) + every explained one).  Test data is always
    # the full example set.
    if entry.get("bg_id"):
        samples = list(parsed["examples"])
        if system_tests := fetch_system_tests(entry):
            entry["_testdata"], entry["_testdata_tag"] = system_tests, "st"
        else:
            entry["_testdata"], entry["_testdata_tag"] = list(parsed["examples"]), "ex"
    else:
        samples = sample_selection(parsed["examples"])

    if dry_run:
        return {"slug": slug, "status": "dry-run", "examples": len(parsed["examples"]),
                "samples": len(samples), "tests": len(entry.get("_testdata") or parsed["examples"])}

    if force and existing:
        return overwrite_problem(client, entry, slug, parsed, samples, existing)
    return create_problem(client, entry, bank_id, slug, parsed, samples, existing=existing)


def create_problem(client, entry, bank_id, slug, parsed, samples, existing=None):
    statement_id = entry["statement_id"]
    create_payload = {
        "bankId": bank_id,
        "slug": slug,
        "locale": "en-US",
        "title": problem_title(entry),
        "statementMode": "custom",
        "sections": build_sections(entry, parsed) + sample_sections(samples),
        "typeCode": "traditional",
        "typeConfig": tc_grader.build_grader_wrap(parsed) or {},
        "visibility": "public",
        "tags": entry["categories"],
        "difficulty": difficulty_of(entry),
        "languages": tc_grader.build_languages(parsed),
        "reason": f"TopCoder import ({problem_title(entry)}, {statement_id})",
    }
    try:
        detail = client.create_problem(create_payload, key=f"tc-create-{statement_id}")
    except RuntimeError as exc:
        if "409" not in str(exc):
            raise
        # The problem already exists server-side (a previous run was
        # interrupted before it could record the state file): refresh it
        # in place instead of failing the batch.
        outcome = overwrite_problem(client, entry, slug, parsed, samples, existing)
        outcome["status"] = "updated"
        return outcome
    publish_full_testdata(client, entry, slug, parsed)
    client.publish_revision(slug, detail["currentRevision"]["id"],
                            f"TopCoder import ({problem_title(entry)})",
                            key=f"tc-publish-{statement_id}")
    return {"slug": slug, "status": "imported",
            "examples": len(parsed["examples"]), "samples": len(samples)}


def overwrite_problem(client, entry, slug, parsed, samples, existing):
    """--force path: refresh statement sections, tags/difficulty and the
    full test-data set on the existing problem (new revisions, history
    preserved).  Falls back to create when the server no longer knows the
    problem (e.g. the database was rebuilt)."""
    statement_id = entry["statement_id"]
    locale = {
        "locale": "en-US",
        "title": problem_title(entry),
        "statementMode": "custom",
        "sections": build_sections(entry, parsed) + sample_sections(samples),
    }
    try:
        client.request("PATCH", f"/problems/{slug}",
                       {"locales": [locale],
                        "reason": f"TopCoder archive re-import ({entry['round']}, {statement_id})"},
                       idempotency_key=f"tc-refresh-{statement_id}")
        client.request("PATCH", f"/problems/{slug}/meta",
                       {"tags": entry["categories"], "difficulty": difficulty_of(entry)},
                       idempotency_key=f"tc-meta-{statement_id}")
        publish_full_testdata(client, entry, slug, parsed)
        return {"slug": slug, "status": "updated",
                "examples": len(parsed["examples"]), "samples": len(samples)}
    except RuntimeError as exc:
        if "404" not in str(exc):
            raise
        # Server lost the problem: recreate from scratch.
        outcome = create_problem(client, entry, bank_id_from_state(existing), slug, parsed, samples)
        outcome["status"] = "recreated"
        return outcome


def bank_id_from_state(existing):
    bank_id = existing.get("bankId") if isinstance(existing, dict) else None
    if not bank_id:
        raise RuntimeError("recreate requires bankId in the state entry")
    return bank_id


def publish_full_testdata(client, entry, slug, parsed):
    """Test data = the problem's full SRM system tests when the mirror
    lists them, else the statement's example set (early-era problems)."""
    statement_id = entry["statement_id"]
    cases = entry.get("_testdata") or parsed["examples"]
    tag = entry.get("_testdata_tag", "ex")
    file_ids = {"statement_id": statement_id}
    for i, case in enumerate(cases, 1):
        file_ids[f"{statement_id}-{tag}{i}"] = {
            "input": client.upload_testdata(slug, "\n".join(case["input"]) + "\n"),
            "answer": client.upload_testdata(slug, case["expected"] + "\n"),
        }
    current = client.request("GET", f"/problems/{slug}/testdata/draft")
    version = current["data"]["version"]
    draft = build_draft(cases, file_ids, tag, expected_version=version)
    # Key includes the target version so repeated --force runs never
    # collide with earlier publish attempts.
    client.publish_testdata(slug, draft, key=f"tc-testdata-{statement_id}-v{version}")


def ensure_topcoder_bank(client, slug="topcoder", display_name="TopCoder"):
    """Create (or reuse) the TopCoder problem bank; imported problems land
    there instead of the default main bank."""
    result = client.request("GET", "/problem-banks")
    for bank in result.get("data", {}).get("items", []):
        if bank.get("slug") == slug:
            return bank["id"]
    created = client.request("POST", "/problem-banks", {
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
        client.request("GET", "/problem-types")
    except RuntimeError as exc:
        raise SystemExit(f"preflight failed: {exc}")
    print("preflight ok")


def main():
    parser = argparse.ArgumentParser(description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--base", default="http://127.0.0.1:8080")
    parser.add_argument("--email", required=True)
    parser.add_argument("--password", required=True)
    parser.add_argument("--source", choices=("bgcoder", "archive"), default="bgcoder",
                        help="problem source: bgcoder mirror (default; archive.topcoder.com "
                             "currently redirects to the marketing site) or the original archive")
    parser.add_argument("--limit", type=int, default=0, help="max problems to process (0 = all)")
    parser.add_argument("--state", default="import-state.json")
    parser.add_argument("--dry-run", action="store_true")
    parser.add_argument("--concurrency", type=int, default=0,
                        help="parallel import workers (default 4 for bgcoder, 8 for archive)")
    parser.add_argument("--sleep", type=float, default=0,
                        help="seconds a worker pauses after each problem "
                             "(default 0.2 for bgcoder, 0.01 for archive)")
    parser.add_argument("--force", action="store_true",
                        help="overwrite previously imported problems instead of skipping them")
    args = parser.parse_args()
    if not args.concurrency:
        args.concurrency = 4 if args.source == "bgcoder" else 8
    if not args.sleep:
        args.sleep = 0.2 if args.source == "bgcoder" else 0.01

    if args.source == "bgcoder":
        entries = list(parse_bgcoder_index(
            http_get(BGCODER_HOME, timeout=60, ua=BROWSER_UA).decode("utf-8", "replace")))
        print(f"bgcoder mirror ids parsed: {len(entries)}")
    else:
        archive = http_get(ARCHIVE_URL, timeout=120).decode("utf-8", "replace")
        entries = list(parse_archive(archive))
        print(f"archive rows parsed: {len(entries)}")

    try:
        state = json.load(open(args.state, encoding="utf-8"))
    except FileNotFoundError:
        state = {"imported": {}}

    client = HsOJClient(args.base, token="")
    client.login(args.email, args.password)
    preflight(client)
    bank_id = ensure_topcoder_bank(client)

    # Task list: pre-skip imported problems (archive entries know their id
    # upfront; bgcoder ids are only known after fetching the print page, so
    # their skip check runs inside the worker).  Cap by --limit.
    tasks = []
    for entry in entries:
        if not args.force and "statement_id" in entry \
                and state["imported"].get(entry["statement_id"]):
            continue
        tasks.append(entry)
    if args.limit:
        tasks = tasks[:args.limit]
    print(f"tasks: {len(tasks)} (source={args.source}, force={args.force}, concurrency={args.concurrency})")

    lock = threading.Lock()
    counters = {"ok": 0, "failed": 0, "skipped": 0, "done": 0}

    def worker(entry):
        try:
            resolved = resolve_entry(entry)
            if resolved is None:
                outcome = {"slug": f"bg{entry['bg_id']}", "status": "skipped",
                           "reason": "mirror has no such problem"}
            else:
                existing = state["imported"].get(entry["statement_id"])
                if existing and not args.force:
                    outcome = {"slug": slugify(entry["name"], entry["round"], entry["statement_id"]),
                               "status": "skipped", "reason": "already imported"}
                else:
                    outcome = import_problem(client, entry, bank_id,
                                             force=args.force, existing=existing,
                                             dry_run=args.dry_run)
            key = entry.get("statement_id") or f"bg{entry['bg_id']}"
            with lock:
                counters["done"] += 1
                seq = counters["done"]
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
                else:
                    counters["skipped"] += 1
                    state["imported"][key] = outcome
                    json.dump(state, open(args.state, "w", encoding="utf-8"),
                              ensure_ascii=False, indent=1)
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

    print(f"done: imported={counters['ok']} skipped={counters['skipped']} failed={counters['failed']}")
    return 1 if counters["failed"] else 0


if __name__ == "__main__":
    sys.exit(main())
