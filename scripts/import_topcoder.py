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
      --email admin@example.com --password ... \
      --limit 100 [--domain topcoder] [--state import-state.json]

State file makes reruns resumable: already-imported statement ids are
skipped (delete the file to force a full re-import).
"""

import argparse
import html
import json
import re
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

BASE = "https://archive.topcoder.com"
ARCHIVE_URL = BASE + "/ProblemArchive"
STATEMENT_URL = BASE + "/ProblemStatement/pm/{}"
IMAGE_FALLBACK_HOSTS = [
    "https://community.topcoder.com/contest/problem/{dir}/{file}",
    "http://www.topcoder.com/contest/problem/{dir}/{file}",
]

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
        yield {
            "statement_id": statement.group(1),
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
        "statement": clean_statement(statement_html),
        "definition": parse_definition(definition_html),
        "notes": strip_tags(notes_html),
        "constraints": strip_tags(constraints_html),
        "examples": parse_examples(examples_html.group(1) if examples_html else ""),
        "images": collect_images(statement_html),
    }
    return result


def clean_statement(html_fragment):
    text = html.unescape(re.sub(r"<[^>]+>", "\n", html_fragment))
    lines = [line.strip() for line in text.split("\n") if line.strip()]
    return "\n".join(lines)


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
    base = re.sub(r"[^a-z0-9]+", "-", name.lower()).strip("-")[:64] or "problem"
    return f"{base}-{statement_id}"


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


def statement_markdown(problem, parsed):
    """Render the statement as markdown, embedding community-host images."""
    parts = []
    division = display_difficulty(problem)
    parts.append(f"> Used in **{problem['round']}** ({problem['date'][:10]}) · "
                 f"Writer: {problem['writer']} · Difficulty: {division} · "
                 f"Categories: {', '.join(problem['categories']) or '—'}\n")
    parts.append(parsed["statement"])
    if parsed["definition"]:
        definition = parsed["definition"]
        parts.append("\n## Definition\n")
        parts.append(f"- Class: `{definition.get('Class', '')}`")
        parts.append(f"- Method: `{definition.get('Method', '')}`")
        parts.append(f"- Parameters: {definition.get('Parameters', '')}")
        parts.append(f"- Returns: {definition.get('Returns', '')}")
        signature = definition.get("Method signature", "")
        if signature:
            parts.append(f"- Method signature: `{signature}`")
    if parsed["notes"]:
        parts.append("\n## Notes\n")
        for note in parsed["notes"]:
            parts.append(f"- {note}")
    if parsed["constraints"]:
        parts.append("\n## Constraints\n")
        for constraint in parsed["constraints"]:
            parts.append(f"- {constraint}")
    if parsed["examples"]:
        parts.append("\n## Examples\n")
        for i, example in enumerate(parsed["examples"], 1):
            parts.append(f"### Example {i}\n")
            for line in example["input"]:
                parts.append(f"```\n{line}\n```")
            parts.append(f"Returns: `{example['expected']}`\n")
            if example["explanation"]:
                parts.append(example["explanation"] + "\n")
    return "\n".join(parts)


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


def build_draft(examples, file_ids, statement_id):
    """Visible sample testdata draft from the selected examples."""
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
        "typeCode": "tc_class", "subtaskMode": False,
        "groups": [{"name": "samples", "scoringType": "sum",
                    "scoreWeight": 100, "cases": cases}],
        "reason": "TopCoder archive import: sample tests",
    }


# ---------------------------------------------------------------------------
# Main


def import_problem(client, entry, bank_id, dry_run=False):
    statement_id = entry["statement_id"]
    slug = slugify(entry["name"], entry["round"], statement_id)
    raw = http_get(STATEMENT_URL.format(statement_id)).decode("utf-8", "replace")
    parsed = parse_statement(raw)
    if not parsed["definition"].get("Class") or not parsed["examples"]:
        return {"slug": slug, "status": "skipped",
                "reason": "missing class definition or examples"}

    markdown = statement_markdown(entry, parsed)
    samples = sample_selection(parsed["examples"])

    if dry_run:
        return {"slug": slug, "status": "dry-run", "examples": len(parsed["examples"]),
                "samples": len(samples)}

    create_payload = {
        "bankId": bank_id,
        "slug": slug,
        "locale": "en-US",
        "title": f"{entry['name']} ({entry['round']})",
        "statementMode": "markdown",
        "statement": markdown,
        "typeCode": "tc_class",
        "typeConfig": {},
        "visibility": "public",
        "tags": entry["categories"],
        "difficulty": difficulty_of(entry),
        "allowedLanguages": [
            "cpp/11", "cpp/14", "cpp/17", "cpp/20", "cpp/23",
            "java/8", "java/11", "java/17", "java/21", "java/25",
            "pascal/fpc",
        ],
        "reason": f"TopCoder archive import ({entry['round']}, {statement_id})",
    }
    detail = client.create_problem(create_payload, key=f"tc-create-{statement_id}")

    file_ids = {}
    for offset, index in enumerate(
            [i for i, ex in enumerate(parsed["examples"]) if ex in samples], 1):
        example = parsed["examples"][index]
        key = f"{statement_id}-ex{index + 1}"
        file_ids[key] = {
            "input": client.upload_testdata(slug, "\n".join(example["input"]) + "\n"),
            "answer": client.upload_testdata(slug, example["expected"] + "\n"),
        }
    draft = build_draft(samples, file_ids, statement_id)
    client.publish_testdata(slug, draft, key=f"tc-testdata-{statement_id}")
    client.publish_revision(slug, detail["currentRevision"]["id"],
                            f"TopCoder archive import ({entry['round']})",
                            key=f"tc-publish-{statement_id}")
    return {"slug": slug, "status": "imported",
            "examples": len(parsed["examples"]), "samples": len(draft["groups"][0]["cases"])}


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
    parser.add_argument("--limit", type=int, default=0, help="max problems to import (0 = all)")
    parser.add_argument("--state", default="import-state.json")
    parser.add_argument("--dry-run", action="store_true")
    parser.add_argument("--sleep", type=float, default=0.35, help="seconds between fetches")
    args = parser.parse_args()

    archive = http_get(ARCHIVE_URL).decode("utf-8", "replace")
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

    ok = failed = skipped = 0
    for entry in entries:
        if args.limit and ok >= args.limit:
            break
        statement_id = entry["statement_id"]
        if statement_id in state["imported"]:
            continue
        try:
            outcome = import_problem(client, entry, bank_id, dry_run=args.dry_run)
            print(f"[{ok + failed + skipped + 1}] {entry['name']} ({entry['round']}): {outcome}")
            if outcome["status"] in ("imported", "dry-run"):
                ok += 1
                state["imported"][statement_id] = outcome
                json.dump(state, open(args.state, "w", encoding="utf-8"),
                          ensure_ascii=False, indent=1)
            else:
                skipped += 1
                state["imported"][statement_id] = outcome
                json.dump(state, open(args.state, "w", encoding="utf-8"),
                          ensure_ascii=False, indent=1)
        except Exception as exc:  # noqa: BLE001 - keep the batch alive
            failed += 1
            print(f"[!] {entry['name']} ({entry['round']}, id {statement_id}) FAILED: {exc}",
                  file=sys.stderr)
        time.sleep(args.sleep)

    print(f"done: imported={ok} skipped={skipped} failed={failed}")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
