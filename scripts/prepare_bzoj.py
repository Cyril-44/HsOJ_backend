#!/usr/bin/env python3
"""Prepare a deterministic, read-only JSONL manifest for the BZOJ archive.

The MariaDB dump is parsed as inert text.  No SQL is executed and only the
problem/content/file/judge tables are read; account and submission tables are
never inspected.  Source statements come from bzojch's canonical p/<id>.html.
"""

from __future__ import annotations

import argparse
import html
from html.parser import HTMLParser
import hashlib
import json
from pathlib import Path
import re
import sys


class SQLValueReader:
    """Small parser for one INSERT VALUES payload (quoted strings/tuples)."""

    def __init__(self, text: str):
        self.s, self.i = text, 0

    def ws(self):
        while self.i < len(self.s) and self.s[self.i].isspace():
            self.i += 1

    def value(self):
        self.ws()
        if self.s[self.i] == "'":
            self.i += 1
            out = []
            while self.i < len(self.s):
                c = self.s[self.i]
                self.i += 1
                if c == "\\" and self.i < len(self.s):
                    n = self.s[self.i]
                    self.i += 1
                    out.append({"0": "\0", "b": "\b", "n": "\n", "r": "\r", "t": "\t", "Z": "\x1a"}.get(n, n))
                elif c == "'":
                    if self.i < len(self.s) and self.s[self.i] == "'":
                        self.i += 1
                        out.append("'")
                    else:
                        return "".join(out)
                else:
                    out.append(c)
            raise ValueError("unterminated SQL string")
        start = self.i
        while self.i < len(self.s) and self.s[self.i] not in ",)":
            self.i += 1
        raw = self.s[start:self.i].strip()
        if raw == "NULL":
            return None
        try:
            return int(raw)
        except ValueError:
            return raw

    def rows(self):
        while self.i < len(self.s):
            self.ws()
            if self.i >= len(self.s):
                break
            if self.s[self.i] == ";":
                break
            if self.s[self.i] != "(":
                raise ValueError("expected SQL tuple")
            self.i += 1
            row = []
            while True:
                row.append(self.value())
                self.ws()
                c = self.s[self.i]
                self.i += 1
                if c == ")":
                    break
                if c != ",":
                    raise ValueError("expected SQL value separator")
            yield row
            self.ws()
            if self.i < len(self.s) and self.s[self.i] == ",":
                self.i += 1


def read_insert_rows(dump: str, table: str):
    prefix = f"INSERT INTO `{table}` VALUES "
    for line in dump.splitlines():
        if line.startswith(prefix):
            yield from SQLValueReader(line[len(prefix):]).rows()


class MainExtractor(HTMLParser):
    VOID = {"area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr"}
    def __init__(self):
        super().__init__(convert_charrefs=False)
        self.depth = 0
        self.parts = []
        self.started = False

    def handle_starttag(self, tag, attrs):
        if not self.started and tag == "main":
            self.started, self.depth = True, 1
        elif self.started and self.depth and tag not in self.VOID:
            self.depth += 1
        if self.depth:
            self.parts.append(self.get_starttag_text())

    def handle_startendtag(self, tag, attrs):
        if self.depth:
            self.parts.append(self.get_starttag_text())

    def handle_endtag(self, tag):
        if self.depth:
            self.parts.append(f"</{tag}>")
            if tag == "main":
                self.depth = 0
            elif tag not in self.VOID:
                self.depth -= 1

    def handle_data(self, data):
        if self.depth:
            self.parts.append(data)

    def handle_entityref(self, name):
        if self.depth:
            self.parts.append(f"&{name};")

    def handle_charref(self, name):
        if self.depth:
            self.parts.append(f"&#{name};")


def statement(path: Path):
    raw = path.read_bytes()
    try:
        source = raw.decode("utf-8")
    except UnicodeDecodeError:
        # A few legacy pages have invalid byte sequences in embedded content;
        # their surrounding HTML and title are UTF-8, so replace only those
        # malformed bytes instead of corrupting the valid Chinese text.
        source = raw.decode("utf-8", errors="replace")
    title_match = re.search(r"<title>\s*\d+\s*[:：](.*?)</title>", source, re.S | re.I)
    title = html.unescape(re.sub(r"<[^>]+>", "", title_match.group(1))).strip() if title_match else ""
    if not title:
        title = f"BZOJ {path.stem}"
    parser = MainExtractor()
    parser.feed(source)
    if not parser.parts:
        raise ValueError(f"canonical page has no main body: {path.name}")
    body = "".join(parser.parts).strip()
    # A few archive filenames literally contain `?` (for example, a copied
    # legacy PHP query string).  Treat the complete local href as a filename;
    # do not parse it as a URL query.
    links = sorted(set(re.findall(r"(?:src|href)=[\"']\.\./file/([^\"'#]+)", body, re.I)))
    return title, body, links


def load_dump(path: Path):
    # Decode only the authorized dump as inert text.  Do not display or log its
    # contents.  Table names are hard-coded and exclude all account tables.
    # A small number of legacy content literals in the dump contain bytes
    # invalid under UTF-8.  Replacement decoding is sufficient for row keys,
    # UUIDs, sizes and JSON config structure; source HTML remains strict UTF-8.
    dump = path.read_text(encoding="utf-8", errors="replace")
    problems = {}
    for row in read_insert_rows(dump, "problem"):
        if row[1] is not None and 1000 <= int(row[1]) <= 5999:
            problems[int(row[0])] = {"displayId": int(row[1]), "type": row[2]}
    content = {}
    for row in read_insert_rows(dump, "localized_content"):
        object_id, kind, locale, data = row[:4]
        if kind in ("ProblemTitle", "ProblemContent") and int(object_id) in problems:
            content.setdefault(int(object_id), {})[(kind, locale)] = data
    file_sizes = {str(row[1]): int(row[2]) for row in read_insert_rows(dump, "file")}
    problem_files = {}
    for row in read_insert_rows(dump, "problem_file"):
        pid, kind, filename, uuid = row[:4]
        if int(pid) in problems:
            problem_files.setdefault(int(pid), []).append({"category": kind, "filename": filename, "uuid": uuid, "size": file_sizes.get(str(uuid))})
    configs = {}
    for row in read_insert_rows(dump, "problem_judge_info"):
        if int(row[0]) in problems:
            try:
                configs[int(row[0])] = {"judgeInfo": json.loads(row[1]), "submittable": bool(row[2])}
            except (TypeError, json.JSONDecodeError):
                configs[int(row[0])] = {"judgeInfoRaw": row[1], "submittable": bool(row[2])}
    samples = {}
    for row in read_insert_rows(dump, "problem_sample"):
        if int(row[0]) in problems:
            try:
                samples[int(row[0])] = json.loads(row[1])
            except (TypeError, json.JSONDecodeError):
                samples[int(row[0])] = None
    return problems, content, problem_files, configs, samples


def build(dump_path: Path, source_root: Path):
    problems, content, files, configs, samples = load_dump(dump_path)
    source_ids = {int(p.stem) for p in (source_root / "p").glob("*.html") if p.stem.isdigit()}
    selected = sorted((pid, p) for pid, p in problems.items() if p["displayId"] in source_ids)
    records = []
    stats = {"range_candidates": len(problems), "source_pages": len(source_ids), "matched": len(selected), "source_without_dump": len(source_ids - {p["displayId"] for p in problems.values()}), "dump_without_source": len({p["displayId"] for p in problems.values()} - source_ids), "duplicate_display_ids": 0, "title_fallbacks": 0, "missing_title": 0, "missing_body": 0, "missing_judge_config": 0, "missing_file_sizes": 0}
    counts = {}
    for p in problems.values():
        counts[p["displayId"]] = counts.get(p["displayId"], 0) + 1
    stats["duplicate_display_ids"] = sum(n - 1 for n in counts.values() if n > 1)
    for internal_id, problem in selected:
        public_id = problem["displayId"]
        source = source_root / "p" / f"{public_id}.html"
        title, body, refs = statement(source)
        if title == f"BZOJ {public_id}":
            stats["title_fallbacks"] += 1
        localized = content.get(internal_id, {})
        if not any(k[0] == "ProblemTitle" for k in localized):
            stats["missing_title"] += 1
        if not any(k[0] == "ProblemContent" for k in localized):
            stats["missing_body"] += 1
        if internal_id not in configs:
            stats["missing_judge_config"] += 1
        attachments = files.get(internal_id, [])
        for asset in attachments:
            if asset["size"] is None:
                stats["missing_file_sizes"] += 1
        limitations = []
        checker_path = None
        by_name = {a["filename"]: a for a in attachments}
        statement_assets = []
        for ref in refs:
            # Preserve local media referenced by canonical statement HTML.  The
            # source archive itself supplies these bytes; dump AdditionalFile
            # entries are separately retained if a source name matches.
            asset_path = source_root / "file" / Path(ref).name
            if asset_path.is_file():
                statement_assets.append({"filename": asset_path.name,
                                         "sourcePath": asset_path.relative_to(source_root).as_posix(),
                                         "size": asset_path.stat().st_size,
                                         "sha256": hashlib.sha256(asset_path.read_bytes()).hexdigest()})
            elif Path(ref).name in by_name:
                statement_assets.append(by_name[Path(ref).name])
        test_files = sorted(({"path": a["filename"], "uuid": a["uuid"], "size": a["size"]}
                             for a in attachments if a["category"] == "TestData"), key=lambda a: a["path"])
        test_by_name = {f["path"]: f for f in test_files}
        input_bases = {f["path"][:-3] for f in test_files if f["path"].endswith(".in")}
        output_bases = {f["path"][:-4] for f in test_files if f["path"].endswith(".out")}
        paired_bases = input_bases & output_bases
        unmatched_bases = input_bases ^ output_bases
        if unmatched_bases:
            limitations.append(f"{len(unmatched_bases)} test input/output basenames do not have an exact pair")
        def test_order(base):
            match = re.search(r"(\d+)$", base)
            return (int(match.group(1)) if match else 2**63, base)
        cases = [{"inputPath": base + ".in", "outputPath": base + ".out"}
                 for base in sorted(paired_bases, key=test_order)]
        judge = configs.get(internal_id, {}).get("judgeInfo", {})
        checker = judge.get("checker") if isinstance(judge, dict) else None
        config = None
        if isinstance(judge, dict):
            config = {"timeLimitMs": judge.get("timeLimit"),
                      "memoryLimitKb": judge.get("memoryLimit", 0) * 1024 if isinstance(judge.get("memoryLimit"), (int, float)) else None,
                      "runSamples": judge.get("runSamples"),
                      "comparison": checker}
            checker_path = checker.get("filename") if isinstance(checker, dict) and checker.get("type") == "custom" else None
            if checker_path and checker_path not in test_by_name:
                limitations.append("custom checker source is referenced by config but its object is absent from TestData files")
                checker_path = None
            if judge.get("subtasks"):
                limitations.append("source subtasks are present but have not been converted")
        if configs.get(internal_id, {}).get("judgeInfoRaw") is not None:
            limitations.append("judgeInfo is not valid JSON and cannot be mapped")
        records.append({"source": "bzojch", "displayId": public_id, "title": title, "bodyHtml": body,
                        "statementAttachments": statement_assets, "testFiles": test_files,
                        "typeCode": "traditional", "checkerPath": checker_path, "interactorPath": None,
                        "typeConfig": config,
                        "testGroups": ([{"name": "default", "cases": cases}] if cases else []),
                        "samples": samples.get(internal_id, []), "limitations": limitations})
    return records, stats


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--dump", type=Path, required=True)
    ap.add_argument("--source", type=Path, required=True, help="read-only bzojch checkout")
    ap.add_argument("--output", type=Path, help="write JSONL manifest; omit for counts only")
    args = ap.parse_args()
    records, stats = build(args.dump, args.source)
    print(json.dumps(stats, ensure_ascii=False, sort_keys=True))
    if args.output:
        args.output.parent.mkdir(parents=True, exist_ok=True)
        with args.output.open("w", encoding="utf-8", newline="\n") as out:
            for record in records:
                out.write(json.dumps(record, ensure_ascii=False, sort_keys=True, separators=(",", ":")) + "\n")


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError) as exc:
        print(f"prepare_bzoj: {exc}", file=sys.stderr)
        raise SystemExit(2)
