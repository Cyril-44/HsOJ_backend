#!/usr/bin/env python3
"""TopCoder SRM problem archive importer for HsOJ.

Reproducible end-to-end pipeline:
  1. Fetch https://archive.topcoder.com/ProblemArchive (one page, ~18 MB).
  2. Parse problem rows: name, round, date, writer, categories, div levels.
  3. For each problem: fetch the statement page, parse statement text,
     Definition (class/method/signature), constraints and Examples
     (input lines + Returns + optional explanation).
  4. Import into HsOJ as a `tc_class` problem in the `topcoder` domain with
     per-problem language pinning, sample testdata (visible), examples with
     explanations flagged, and TopCoder categories as tags.

Sample-test selection rule (user-specified):
  take the first min(n/2, 5) examples, extended with every example that
  carries an explanation, deduplicated preserving order.

Usage:
  python3 scripts/import_topcoder.py --base http://127.0.0.1:8080 \
      --email admin@example.com --password ... [--limit 100] \
      [--concurrency 4] [--sleep 0.1] [--force] [--state import-state.json]

Resumable via the state file (keyed by statement id): by default
already-imported problems are skipped; with --force they are refreshed
in place (statement sections, tags/difficulty and the full test-data
set are republished as new revisions; history is preserved, and a
problem the server no longer knows is recreated).  --concurrency N
runs N import workers in parallel; --sleep throttles each worker
between problems.  Only the current API/database contract is supported.
"""

import argparse
import html
import json
import re
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor

BASE = "https://archive.topcoder.com"
ARCHIVE_URL = BASE + "/ProblemArchive"
STATEMENT_URL = BASE + "/ProblemStatement/pm/{}"
DIFFICULTY_BY_LEVEL = {
    ("1", "1"): "hard", ("1", "2"): "medium", ("1", "3"): "hard",
    ("2", "1"): "easy", ("2", "2"): "easy", ("2", "3"): "medium",
}


def http_get(url, timeout=30, retries=3):
    last = None
    for attempt in range(retries):
        try:
            req = urllib.request.Request(url, headers={"User-Agent": "hsoj-importer/1.0"})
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
        "notes": strip_tags(notes_html),
        "constraints": strip_tags(constraints_html),
        "examples": parse_examples(examples_html.group(1) if examples_html else ""),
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
    """Definition sections are <dl><dt>key</dt><dd>value</dd>...</dl>
    (verified uniform across 2001-2024 archive pages)."""
    definition = {}
    for key, value in re.findall(r"<dt>(.*?)</dt>\s*<dd>(.*?)</dd>", html_fragment, re.S):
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
    if entry["div1_level"]:
        return {"1": "hard", "2": "medium", "3": "hard"}[entry["div1_level"]]
    if entry["div2_level"]:
        return {"1": "easy", "2": "easy", "3": "medium"}[entry["div2_level"]]
    return "unrated"


def display_difficulty(entry):
    """Div1 3 -> Div1 2 -> Div1 1 / Div2 3 -> Div2 2 -> Div2 1 (hard→easy)."""
    if entry["div1_level"]:
        return f"Div1 {entry['div1_level']}"
    if entry["div2_level"]:
        return f"Div2 {entry['div2_level']}"
    return "unrated"


# ---------------------------------------------------------------------------
# Per-language starter templates generated from the Definition signature.

TC_TYPE_MAP = {
    "int":      {"cpp": "int",            "java": "int",       "pascal": "longint"},
    "int[]":    {"cpp": "vector<int>",    "java": "int[]",     "pascal": "array of longint"},
    "long":     {"cpp": "long long",      "java": "long",      "long": "long"},
    "long[]":   {"cpp": "vector<long long>", "java": "long[]", "pascal": "array of int64"},
    "String":   {"cpp": "string",         "java": "String",    "pascal": "AnsiString"},
    "String[]": {"cpp": "vector<string>", "java": "String[]",  "pascal": "array of AnsiString"},
    "double":   {"cpp": "double",         "java": "double",    "pascal": "double"},
    "double[]": {"cpp": "vector<double>", "java": "double[]",  "pascal": "array of double"},
    "bool":     {"cpp": "bool",           "java": "boolean",   "pascal": "boolean"},
    "char":     {"cpp": "char",           "java": "char",      "pascal": "char"},
}

SIGNATURE_PATTERN = re.compile(
    r"\s*([A-Za-z0-9_\[\]]+)\s+([A-Za-z0-9_]+)\s*\((.*)\)\s*$", re.S)

DEFAULT_RETURNS = {
    "int": "0", "long": "0", "long long": "0", "double": "0",
    "String": '""', "bool": "false", "char": "'\\0'",
}


def parse_signature(signature):
    """Return (return_type, method_name, [(type, name), ...])."""
    match = SIGNATURE_PATTERN.match(signature or "")
    if not match:
        return None
    ret, method, params_text = match.group(1), match.group(2), match.group(3).strip()
    params = []
    if params_text:
        for i, chunk in enumerate(params_text.split(",")):
            chunk = chunk.strip()
            if not chunk:
                continue
            parts = chunk.rsplit(" ", 1)
            if len(parts) == 2:
                params.append((parts[0].strip(), parts[1].strip()))
            else:
                params.append((chunk, f"param{i}"))
    return ret, method, params


def mapped(tc_type, language):
    return TC_TYPE_MAP.get(tc_type, {}).get(language, tc_type)


def default_return(ret_type, language):
    cpp_type = TC_TYPE_MAP.get(ret_type, {}).get("cpp", ret_type)
    if cpp_type.startswith("vector"):
        return "{}"
    return DEFAULT_RETURNS.get(ret_type, DEFAULT_RETURNS.get(cpp_type, ""))


def cpp_template(class_name, ret, method, params):
    rendered = ", ".join(f"{mapped(t, 'cpp')} {n}" for t, n in params)
    body = default_return(ret, "cpp")
    return (
        "#include <bits/stdc++.h>\nusing namespace std;\n\n"
        f"class {class_name} {{\n  public:\n"
        f"    {mapped(ret, 'cpp')} {method}({rendered}) {{\n"
        f"        // TODO: solve\n        return {body};\n    }}\n}};\n"
    )


def java_template(class_name, ret, method, params):
    rendered = ", ".join(f"{mapped(t, 'java')} {n}" for t, n in params)
    body = default_return(ret, "java")
    if mapped(ret, "java") == "String":
        body = '""'
    if mapped(ret, "java") == "boolean":
        body = "false"
    if mapped(ret, "java") == "boolean":
        body = "false"
    return (
        "import java.util.*;\n\n"
        f"public class {class_name} {{\n"
        f"    public {mapped(ret, 'java')} {method}({rendered}) {{\n"
        f"        // TODO: solve\n        return {body};\n    }}\n}}\n"
    )


def pascal_template(class_name, ret, method, params):
    # Pascal separates parameter groups with semicolons.
    rendered = "; ".join(f"{n}: {mapped(t, 'pascal')}" for t, n in params)
    unit_ret = mapped(ret, "pascal")
    return (
        "{$mode objfpc}{$H+}\nuses SysUtils, Math;\n\n"
        f"type\n  T{class_name} = class\n"
        f"    function {method}({rendered}): {unit_ret};\n  end;\n\n"
        f"function T{class_name}.{method}({rendered}): {unit_ret};\nbegin\n"
        f"  Result := {default_return(ret, 'pascal') or '0'};\nend;\n\n"
        "begin\nend.\n"
    )


def build_languages(parsed, cpp_options="-O2"):
    """The pinned TopCoder language list: C++ 11-23 / Java 8-25 /
    Free Pascal, each carrying a starter template generated from the
    Definition signature."""
    definition = parsed.get("definition") or {}
    signature = definition.get("Method signature", "")
    class_name = definition.get("Class", "Solution")
    parsed_signature = parse_signature(signature)
    languages = []
    cpp = cpp_template(class_name, *(parsed_signature[0], parsed_signature[1], parsed_signature[2])) if parsed_signature else ""
    java = java_template(class_name, *parsed_signature[0:3]) if parsed_signature else ""
    pascal = pascal_template(class_name, *parsed_signature[0:3]) if parsed_signature else ""
    for version in ("11", "14", "17", "20", "23"):
        languages.append({"language": "cpp", "version": version, "options": cpp_options, "template": cpp})
    for version in ("8", "11", "17", "21", "25"):
        languages.append({"language": "java", "version": version, "template": java})
    languages.append({"language": "pascal", "version": "fpc", "template": pascal})
    return languages


def build_sections(problem, parsed):
    """Custom-mode sections: Info / Statement / Definition / Constraints
    (markdown blocks)."""
    base = "https://archive.topcoder.com"
    info = [f"- Original problem: [{problem['name']}]({base}/ProblemStatement/pm/{problem['statement_id']})"]
    if problem.get("round_id"):
        info.append(f"- Round: [{problem['round']}]({base}/RoundOverview/rd/{problem['round_id']})"
                    f" · [Statistics]({base}/ProblemDetail/rd/{problem['round_id']}/pm/{problem['statement_id']})")
    else:
        info.append(f"- Round: {problem['round']}")
    info.append(f"- Writer: {problem['writer']} · Date: {problem['date'][:10]}")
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
        convention.append("### Constraints\n")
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


def build_draft(examples, file_ids, statement_id, expected_version):
    """Test-data publish payload carrying the full example set."""
    cases = []
    for i, example in enumerate(examples, 1):
        key = f"{statement_id}-ex{i}"
        if key not in file_ids:
            continue
        cases.append({
            "type": "tc_class", "weight": 1,
            "input": {"fileId": file_ids[key]["input"]},
            "expectedOutput": {"fileId": file_ids[key]["answer"]},
        })
    return {
        "expectedVersion": expected_version,
        "typeCode": "tc_class", "subtaskMode": False,
        "groups": [{"name": "samples", "scoringType": "sum",
                    "scoreWeight": 100, "cases": cases}],
        "reason": "TopCoder archive import: full example set as test data",
    }


# ---------------------------------------------------------------------------
# Main


def import_problem(client, entry, bank_id, force=False, existing=None, dry_run=False):
    """Fetch, parse and import (or, with force + existing state, overwrite)
    one archive problem.  The slug is deterministic: tc<statement_id>."""
    statement_id = entry["statement_id"]
    slug = slugify(entry["name"], entry["round"], statement_id)
    raw = http_get(STATEMENT_URL.format(statement_id)).decode("utf-8", "replace")
    parsed = parse_statement(raw)
    if not parsed["definition"].get("Class") or not parsed["examples"]:
        return {"slug": slug, "status": "skipped",
                "reason": "missing class definition or examples"}

    # Statement samples = first min(n/2, 5) + every explained one;
    # test data = the full example set.
    samples = sample_selection(parsed["examples"])

    if dry_run:
        return {"slug": slug, "status": "dry-run", "examples": len(parsed["examples"]),
                "samples": len(samples)}

    if force and existing:
        return overwrite_problem(client, entry, slug, parsed, samples, existing)
    return create_problem(client, entry, bank_id, slug, parsed, samples, existing=existing)


def create_problem(client, entry, bank_id, slug, parsed, samples, existing=None):
    statement_id = entry["statement_id"]
    create_payload = {
        "bankId": bank_id,
        "slug": slug,
        "locale": "en-US",
        "title": f"{entry['name']} ({entry['round']})",
        "statementMode": "custom",
        "sections": build_sections(entry, parsed) + sample_sections(samples),
        "typeCode": "tc_class",
        "typeConfig": {},
        "visibility": "public",
        "tags": entry["categories"],
        "difficulty": difficulty_of(entry),
        "languages": build_languages(parsed),
        "reason": f"TopCoder archive import ({entry['round']}, {statement_id})",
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
                            f"TopCoder archive import ({entry['round']})",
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
        "title": f"{entry['name']} ({entry['round']})",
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
    statement_id = entry["statement_id"]
    file_ids = {}
    for i, example in enumerate(parsed["examples"], 1):
        key = f"{statement_id}-ex{i}"
        file_ids[key] = {
            "input": client.upload_testdata(slug, "\n".join(example["input"]) + "\n"),
            "answer": client.upload_testdata(slug, example["expected"] + "\n"),
        }
    current = client.request("GET", f"/problems/{slug}/testdata/draft")
    version = current["data"]["version"]
    draft = build_draft(parsed["examples"], file_ids, statement_id, expected_version=version)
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
    """Fail fast with an actionable message when the running backend is
    older than the TopCoder support (tc_class type, allowedLanguages)."""
    try:
        result = client.request("GET", "/problem-types")
    except RuntimeError as exc:
        raise SystemExit(f"preflight failed: {exc}")
    types = {item.get("code") for item in result.get("data", {}).get("items", [])}
    if "tc_class" not in types:
        raise SystemExit(
            "this backend does not support the tc_class problem type — it is "
            "running a build from before the TopCoder support landed. "
            "Rebuild and restart the API (go build -o bin/api ./cmd/api && "
            "restart), then rerun this script; failed problems are not "
            "recorded in the state file, so everything retries from the top."
        )
    print("preflight ok: tc_class supported")


def main():
    parser = argparse.ArgumentParser(description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--base", default="http://127.0.0.1:8080")
    parser.add_argument("--email", required=True)
    parser.add_argument("--password", required=True)
    parser.add_argument("--limit", type=int, default=0, help="max problems to process (0 = all)")
    parser.add_argument("--state", default="import-state.json")
    parser.add_argument("--dry-run", action="store_true")
    parser.add_argument("--concurrency", type=int, default=4,
                        help="parallel import workers (1 = sequential)")
    parser.add_argument("--sleep", type=float, default=0.1,
                        help="seconds a worker pauses after each problem")
    parser.add_argument("--force", action="store_true",
                        help="overwrite previously imported problems instead of skipping them")
    args = parser.parse_args()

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

    # Task list: skip imported problems unless --force; cap by --limit.
    tasks = []
    for entry in entries:
        existing = state["imported"].get(entry["statement_id"])
        if not args.force and existing:
            continue
        tasks.append((entry, existing))
    if args.limit:
        tasks = tasks[:args.limit]
    print(f"tasks: {len(tasks)} (force={args.force}, concurrency={args.concurrency})")

    lock = threading.Lock()
    counters = {"ok": 0, "failed": 0, "skipped": 0, "done": 0}

    def worker(task):
        entry, existing = task
        try:
            outcome = import_problem(client, entry, bank_id,
                                     force=args.force, existing=existing,
                                     dry_run=args.dry_run)
            with lock:
                counters["done"] += 1
                seq = counters["done"]
                print(f"[{seq}] {entry['name']} ({entry['round']}): {outcome}")
                if outcome["status"] in ("imported", "updated", "recreated", "dry-run"):
                    counters["ok"] += 1
                    outcome["bankId"] = bank_id
                    state["imported"][entry["statement_id"]] = outcome
                    json.dump(state, open(args.state, "w", encoding="utf-8"),
                              ensure_ascii=False, indent=1)
                else:
                    counters["skipped"] += 1
                    state["imported"][entry["statement_id"]] = outcome
                    json.dump(state, open(args.state, "w", encoding="utf-8"),
                              ensure_ascii=False, indent=1)
        except Exception as exc:  # noqa: BLE001 - keep the batch alive
            with lock:
                counters["done"] += 1
                counters["failed"] += 1
                print(f"[!] {entry['name']} ({entry['round']}, id {entry['statement_id']}) FAILED: {exc}",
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
