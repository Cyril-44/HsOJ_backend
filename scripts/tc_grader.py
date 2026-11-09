"""Grader + starter-template generation for TopCoder imports.

TopCoder problems are imported as plain traditional problems.  The judge
semantics (read the parameter values from stdin, call the solution class,
print the return value) live inside a grader split across the problem's
wrap fragments: the prepend carries the stdin reader and the canonical
printer, the user source in the middle defines the solution class, and the
append owns main() — so main always sees the complete type.  Neither
fragment is shown to users; users only get the starter template.

Input leniency (the reader parses the whole of stdin as one token stream):
parameters may sit on one line or one per line, list elements may wrap
across lines ({"a",
 "b"} parses exactly like {"a","b"}), any whitespace run between tokens is
ignored, and quoted strings may span lines.

Output canonicalization: the grader prints the return value in one fixed
TopCoder serialization — strings quoted and escaped, lists as {a,b} joined
with single commas, doubles with 10 significant digits (matching C's
"%.10g").  Expected outputs are normalized to that very same form by
normalize_expected, so the judge's line comparison always lines up.
"""

import re
import shutil
import subprocess
import tempfile

TC_TYPE_MAP = {
    "int":      {"cpp": "int",                "parse": "int"},
    "int[]":    {"cpp": "vector<int>",        "parse": "list<int>"},
    "long":     {"cpp": "long long",          "parse": "long long"},
    "long[]":   {"cpp": "vector<long long>",  "parse": "list<long long>"},
    "double":   {"cpp": "double",             "parse": "double"},
    "double[]": {"cpp": "vector<double>",     "parse": "list<double>"},
    "String":   {"cpp": "string",             "parse": "string"},
    "String[]": {"cpp": "vector<string>",     "parse": "list<string>"},
    "bool":     {"cpp": "bool",               "parse": "bool"},
    "bool[]":   {"cpp": "vector<bool>",       "parse": "list<bool>"},
    "char":     {"cpp": "char",               "parse": "char"},
}

SIGNATURE_PATTERN = re.compile(
    r"\s*(?:public\s+)?([A-Za-z0-9_<>]+(?:\s*\[\])?)\s+([A-Za-z0-9_]+)\s*\((.*)\)\s*$", re.S)

USER_RETURNS = {
    "int": "0", "long": "0", "long long": "0", "double": "0",
    "String": '""', "bool": "false", "char": r"'\0'",
}


def canonical_type(tc_type):
    """Normalize Java-ish signature spellings ('vector <int>', 'boolean',
    stray spaces) to the TC_TYPE_MAP keys."""
    text = re.sub(r"\s+", "", tc_type or "")
    if text.startswith("vector<") and text.endswith(">"):
        text = text[len("vector<"):-1] + "[]"
    return {"boolean": "bool", "boolean[]": "bool[]"}.get(text, text)


def parse_signature(signature):
    """Return (return_type, method_name, [(type, name), ...]) with all
    types canonicalized, or None when the signature is missing/unknown."""
    match = SIGNATURE_PATTERN.match(signature or "")
    if not match:
        return None
    ret = canonical_type(match.group(1))
    if ret not in TC_TYPE_MAP:
        return None
    method, params_text = match.group(2), match.group(3).strip()
    params = []
    if params_text:
        for i, chunk in enumerate(params_text.split(",")):
            chunk = chunk.strip()
            if not chunk:
                continue
            parts = chunk.rsplit(" ", 1)
            if len(parts) == 2:
                tc_type, name = canonical_type(parts[0]), parts[1].strip()
            else:
                tc_type, name = canonical_type(chunk), f"param{i}"
            if tc_type not in TC_TYPE_MAP:
                return None
            params.append((tc_type, name))
    return ret, method, params


def cpp_type(tc_type):
    return TC_TYPE_MAP.get(tc_type, {}).get("cpp", tc_type)


def user_template(class_name, parsed_signature):
    """Starter code shown to users: the solution class without main (the
    appended grader provides it)."""
    ret, method, params = parsed_signature
    rendered = ", ".join(f"{cpp_type(t)} {n}" for t, n in params)
    ret_cpp = cpp_type(ret)
    fallback = "{}" if ret_cpp.startswith("vector") else USER_RETURNS.get(ret, "")
    return (
        "// Judge note: the standard library is already included and the\n"
        "// hidden grader owns main() — implement the method below.\n"
        "class {cn} {{\n  public:\n"
        "    {ret} {m}({params}) {{\n"
        "        // TODO: solve\n"
        "        return {fallback};\n"
        "    }}\n}};\n"
    ).format(cn=class_name, ret=ret_cpp, m=method, params=rendered, fallback=fallback)


PREPEND = r"""// --- HsOJ TopCoder grader helpers (prepended; not visible to users) ---
#include <bits/stdc++.h>
using namespace std;

// Lenient TopCoder-notation input reader.  The whole of stdin is loaded
// once and parsed as a token stream, so parameters may sit on one line or
// many, list elements may wrap across lines ({"a",
// "b"} parses exactly like {"a","b"}), and any whitespace run between
// tokens is ignored.
static string __tc_buf;
static size_t __tc_pos = 0;

[[noreturn]] static void __tc_die(const string &__what) {
    cerr << "HsOJ TopCoder grader: cannot parse input: " << __what << '\n';
    exit(3);
}

static void __tc_load() {
    static bool __loaded = false;
    if (__loaded) return;
    char __c;
    while (cin.get(__c)) __tc_buf += __c;
    __loaded = true;
}

static bool __tc_space(char __c) {
    return __c == ' ' || __c == '\t' || __c == '\r' || __c == '\n'
        || __c == '\f' || __c == '\v';
}

static void __tc_ws() {
    __tc_load();
    while (__tc_pos < __tc_buf.size() && __tc_space(__tc_buf[__tc_pos])) ++__tc_pos;
}

static char __tc_peek() {
    __tc_ws();
    return __tc_pos < __tc_buf.size() ? __tc_buf[__tc_pos] : '\0';
}

static void __tc_expect(char __c) {
    if (__tc_peek() != __c) __tc_die(string("expected '") + __c + "'");
    ++__tc_pos;
}

// One bare token: a run of characters up to whitespace or a , { } delimiter.
static string __tc_token() {
    __tc_ws();
    size_t __s = __tc_pos;
    while (__tc_pos < __tc_buf.size()) {
        char __c = __tc_buf[__tc_pos];
        if (__tc_space(__c) || __c == ',' || __c == '{' || __c == '}') break;
        ++__tc_pos;
    }
    if (__tc_pos == __s) __tc_die("expected a value");
    return __tc_buf.substr(__s, __tc_pos - __s);
}

// One string value: a quoted literal (escapes \" and \\ — plus \n \t \r;
// raw line breaks are legal inside quotes) or, leniently, a bare token.
static string __tc_string() {
    bool __quoted = __tc_peek() == '"';
    if (__quoted) ++__tc_pos;
    string __out;
    while (__tc_pos < __tc_buf.size()) {
        char __c = __tc_buf[__tc_pos++];
        if (__quoted && __c == '\\') {
            if (__tc_pos >= __tc_buf.size()) __tc_die("truncated escape sequence");
            char __e = __tc_buf[__tc_pos++];
            if (__e == 'n') __out += '\n';
            else if (__e == 't') __out += '\t';
            else if (__e == 'r') __out += '\r';
            else if (__e == '"' || __e == '\\') __out += __e;
            else { __out += '\\'; __out += __e; }
            continue;
        }
        if (__quoted && __c == '"') return __out;
        if (!__quoted && (__tc_space(__c) || __c == ',' || __c == '{'
                          || __c == '}' || __c == '"')) {
            --__tc_pos;
            break;
        }
        __out += __c;
    }
    if (__quoted) __tc_die("unterminated string literal");
    return __out;
}

static long long __tc_ll() {
    string __t = __tc_token();
    size_t __used = 0;
    long long __v = 0;
    try { __v = stoll(__t, &__used); }
    catch (...) { __tc_die("expected an integer, got '" + __t + "'"); }
    if (__used != __t.size()) __tc_die("malformed integer '" + __t + "'");
    return __v;
}

static double __tc_double() {
    string __t = __tc_token();
    size_t __used = 0;
    double __v = 0;
    try { __v = stod(__t, &__used); }
    catch (...) { __tc_die("expected a number, got '" + __t + "'"); }
    if (__used != __t.size()) __tc_die("malformed number '" + __t + "'");
    return __v;
}

static bool __tc_bool() {
    string __t = __tc_token();
    for (char &__c : __t) __c = (char)tolower((unsigned char)__c);
    if (__t == "true" || __t == "1") return true;
    if (__t == "false" || __t == "0") return false;
    __tc_die("expected true or false, got '" + __t + "'");
}

template <typename T>
static T __tc_value() {
    if constexpr (is_same_v<T, string>) return __tc_string();
    else if constexpr (is_same_v<T, char>) {
        string __s = __tc_string();
        if (__s.empty()) __tc_die("empty character value");
        return __s[0];
    }
    else if constexpr (is_same_v<T, double>) return __tc_double();
    else if constexpr (is_same_v<T, bool>) return __tc_bool();
    else return (T)__tc_ll();
}

template <typename T>
static vector<T> __tc_list() {
    vector<T> __out;
    __tc_expect('{');
    if (__tc_peek() == '}') { ++__tc_pos; return __out; }
    for (;;) {
        __out.push_back(__tc_value<T>());
        char __c = __tc_peek();
        if (__c == ',') { ++__tc_pos; continue; }
        if (__c == '}') { ++__tc_pos; break; }
        __tc_die("expected ',' or '}' inside a list");
    }
    return __out;
}

// Canonical TopCoder serialization: strings quoted and escaped, lists as
// {a,b} joined with single commas, doubles at 10 significant digits.
static string __tc_quote(const string &__s) {
    string __out;
    __out += '"';
    for (char __c : __s) {
        if (__c == '"' || __c == '\\') __out += '\\';
        __out += __c;
    }
    __out += '"';
    return __out;
}

static string __tc_fmt(double __d) {
    char __b[64];
    snprintf(__b, sizeof(__b), "%.10g", __d);
    return __b;
}

template <typename T> struct __tc_is_vector : false_type {};
template <typename __E, typename __A> struct __tc_is_vector<vector<__E, __A>> : true_type {};

template <typename T>
static void __tc_write(ostream &__os, const T &__v) {
    if constexpr (__tc_is_vector<T>::value) {
        using __elem = typename T::value_type;
        __os << '{';
        bool __first = true;
        for (const auto &__e : __v) {
            if (!__first) __os << ',';
            __first = false;
            __tc_write(__os, (__elem)__e);
        }
        __os << '}';
    } else if constexpr (is_same_v<T, string>) {
        __os << __tc_quote(__v);
    } else if constexpr (is_same_v<T, char>) {
        __os << '"' << __v << '"';
    } else if constexpr (is_same_v<T, bool>) {
        __os << (__v ? "true" : "false");
    } else if constexpr (is_same_v<T, double>) {
        __os << __tc_fmt(__v);
    } else {
        __os << __v;
    }
}
// --- end grader helpers ---
"""


def append_main(class_name, parsed_signature):
    """main() over the now-complete solution class: read the parameters in
    signature order (lenient TopCoder notation), call the method, print the
    canonical return value."""
    ret, method, params = parsed_signature

    def reader(tc_type):
        kind = TC_TYPE_MAP[tc_type]["parse"]
        if kind.startswith("list<"):
            return f"__tc_list<{kind[len('list<'):-1]}>()"
        return f"__tc_value<{kind}>()"

    reads = "\n    ".join(f"{cpp_type(t)} {n} = {reader(t)};" for t, n in params) \
        or "// no parameters"
    call_args = ", ".join(n for _, n in params)
    return (
        "// --- HsOJ grader main (appended after the user source) ---\n"
        "int main() {\n"
        f"    {reads}\n"
        f"    {class_name} __sol;\n"
        f"    auto __result = __sol.{method}({call_args});\n"
        "    __tc_write(cout, __result);\n"
        "    cout << endl;\n"
        "    return 0;\n"
        "}\n"
        "// --- end grader main ---\n"
    )


def build_languages(parsed, cpp_options="-O2"):
    """TopCoder problems are traditional problems judged as C++: one pinned
    C++ family (17-23, -O2), each version carrying the user starter
    template without main (the grader provides it)."""
    definition = parsed.get("definition") or {}
    class_name = definition.get("Class", "Solution")
    parsed_signature = parse_signature(definition.get("Method signature", ""))
    template = user_template(class_name, parsed_signature) if parsed_signature else ""
    return [{"language": "cpp", "version": version,
             "options": cpp_options, "template": template}
            for version in ("17", "20", "23")]


def build_grader_wrap(parsed):
    """The typeConfig wrap entry: helpers before the user source, main
    after it.  None when the method signature cannot be graded."""
    definition = parsed.get("definition") or {}
    class_name = definition.get("Class", "Solution")
    parsed_signature = parse_signature(definition.get("Method signature", ""))
    if not parsed_signature:
        return None
    return {"wrap": {
        "prepend": {"text": PREPEND},
        "append": {"text": append_main(class_name, parsed_signature)},
    }}


# ---------------------------------------------------------------------------
# Expected-output normalization (Python mirror of the grader's parser and
# canonical printer, so testdata answers equal what the grader prints).


_ASCII_WS = " \t\r\n\v\f"


class _Scanner:
    """The Python twin of the C++ token reader in PREPEND."""

    def __init__(self, text):
        self.text = text
        self.pos = 0

    def ws(self):
        while self.pos < len(self.text) and self.text[self.pos] in _ASCII_WS:
            self.pos += 1

    def peek(self):
        self.ws()
        return self.text[self.pos] if self.pos < len(self.text) else ""

    def expect(self, ch):
        if self.peek() != ch:
            raise ValueError(f"expected {ch!r}")
        self.pos += 1

    def token(self):
        self.ws()
        start = self.pos
        while self.pos < len(self.text):
            c = self.text[self.pos]
            if c in _ASCII_WS or c in ",{}":
                break
            self.pos += 1
        if self.pos == start:
            raise ValueError("expected a value")
        return self.text[start:self.pos]

    def string(self):
        quoted = self.peek() == '"'
        if quoted:
            self.pos += 1
        out = []
        while self.pos < len(self.text):
            c = self.text[self.pos]
            self.pos += 1
            if quoted and c == "\\":
                if self.pos >= len(self.text):
                    raise ValueError("truncated escape sequence")
                e = self.text[self.pos]
                self.pos += 1
                mapped = {"n": "\n", "t": "\t", "r": "\r", '"': '"', "\\": "\\"}
                out.append(mapped.get(e, "\\" + e))
                continue
            if quoted and c == '"':
                return "".join(out)
            if not quoted and (c in _ASCII_WS or c in ',{}"'):
                self.pos -= 1
                break
            out.append(c)
        if quoted:
            raise ValueError("unterminated string literal")
        return "".join(out)


def _scan_value(scanner, tc_type):
    if tc_type.endswith("[]"):
        inner = tc_type[:-2]
        scanner.expect("{")
        items = []
        if scanner.peek() == "}":
            scanner.pos += 1
        else:
            while True:
                items.append(_scan_value(scanner, inner))
                c = scanner.peek()
                if c == ",":
                    scanner.pos += 1
                    continue
                if c == "}":
                    scanner.pos += 1
                    break
                raise ValueError("expected ',' or '}' inside a list")
        return items
    if tc_type in ("String", "char"):
        return scanner.string()
    if tc_type == "double":
        return float(scanner.token())
    if tc_type == "bool":
        token = scanner.token().lower()
        if token in ("true", "1"):
            return True
        if token in ("false", "0"):
            return False
        raise ValueError("expected true or false")
    return int(scanner.token())


def _serialize(value, tc_type):
    if tc_type.endswith("[]"):
        inner = tc_type[:-2]
        return "{" + ",".join(_serialize(item, inner) for item in value) + "}"
    if tc_type in ("String", "char"):
        return '"' + value.replace("\\", "\\\\").replace('"', '\\"') + '"'
    if tc_type == "double":
        return format(value, ".10g")
    if tc_type == "bool":
        return "true" if value else "false"
    return str(value)


def normalize_expected(text, tc_type):
    """Re-serialize one TopCoder 'Returns' value into the grader's
    canonical output form; None when the text does not parse as a single
    value of that type (callers then keep the raw text)."""
    tc_type = canonical_type(tc_type)
    if tc_type not in TC_TYPE_MAP:
        return None
    try:
        scanner = _Scanner(text)
        value = _scan_value(scanner, tc_type)
        scanner.ws()
        if scanner.pos != len(scanner.text):
            return None
        return _serialize(value, tc_type)
    except ValueError:
        return None


# ---------------------------------------------------------------------------
# Offline self-test: --selftest runs it without touching the network or the
# API.  Normalizer cases plus (when g++ exists) compile-and-run checks of
# the generated grader, including the wrapped-across-lines list layout.

_NORMALIZER_CASES = [
    # (raw Returns text, TopCoder return type, canonical output or None)
    ('"yes"', "String", '"yes"'),
    ('"say \\"hi\\""', "String", '"say \\"hi\\""'),
    ('  "a b c"  ', "String", '"a b c"'),
    ("5", "int", "5"),
    ("-17", "int", "-17"),
    ("123456789012", "long", "123456789012"),
    ("2.50", "double", "2.5"),
    ("3.0", "double", "3"),
    ("1e-9", "double", "1e-09"),
    ("1234567.25", "double", "1234567.25"),
    ("true", "bool", "true"),
    ("FALSE", "bool", "false"),
    ('{"a", "b"}', "String[]", '{"a","b"}'),
    ('{"a",\n "b"}', "String[]", '{"a","b"}'),
    ('{ "a" ,\n\t"b" , "c" }', "String[]", '{"a","b","c"}'),
    ("{}", "int[]", "{}"),
    ("{ 1 , 2 , 3 }", "int[]", "{1,2,3}"),
    ('{"", "a"}', "String[]", '{"","a"}'),
    ('{"1", "2"}', "String[]", '{"1","2"}'),
    ("{2.5,3.0}", "double[]", "{2.5,3}"),
    ('"a"', "char", '"a"'),
    ('{"a", "b"} trailing', "String[]", None),
    ('{"a","b"', "String[]", None),
    ("2.5x", "double", None),
    ("1 2", "int", None),
]

_GRADER_CASES = [
    {
        "class_name": "Echo",
        "signature": "public String[] echo(String[] words, String sep)",
        "user": ("class Echo {\n"
                 "  public:\n"
                 "    vector<string> echo(vector<string> words, string sep) {\n"
                 "        return words;\n"
                 "    }\n"
                 "};\n"),
        "runs": [
            ('{"a","b"}\n"x"\n', '{"a","b"}'),
            ('{"a",\n "b"}\n"x"\n', '{"a","b"}'),
            ('{ "a" ,\n\t"b" , "c" }\n-\n', '{"a","b","c"}'),
            ('{"a","b"} "x"\n', '{"a","b"}'),
            ("{}\nx\n", "{}"),
            ('{"say \\"hi\\"", "b"}\n,\n', '{"say \\"hi\\"","b"}'),
        ],
    },
    {
        "class_name": "Mean",
        "signature": "public double mean(int[] xs)",
        "user": ("class Mean {\n"
                 "  public:\n"
                 "    double mean(vector<int> xs) {\n"
                 "        long long s = 0;\n"
                 "        for (int x : xs) s += x;\n"
                 "        return xs.empty() ? 0.0 : (double)s / (double)xs.size();\n"
                 "    }\n"
                 "};\n"),
        "runs": [
            ("{1,2,3,4}\n", "2.5"),
            ("{3}\n", "3"),
            ("{1,\n2,\n3,\n4,\n5,\n6}\n", "3.5"),
            ("{-1,1}\n", "0"),
        ],
    },
    {
        "class_name": "Weigh",
        "signature": "public long weigh(int base, int[] xs, boolean bonus)",
        "user": ("class Weigh {\n"
                 "  public:\n"
                 "    long long weigh(int base, vector<int> xs, bool bonus) {\n"
                 "        long long s = base;\n"
                 "        for (int x : xs) s += x;\n"
                 "        if (bonus) s += 1;\n"
                 "        return s;\n"
                 "    }\n"
                 "};\n"),
        "runs": [
            ("5 {1,2,3} true\n", "12"),
            ("5 {1,2,3}\nfalse\n", "11"),
            ("0 {}\nfalse\n", "0"),
        ],
    },
]


def selftest(quiet=False):
    """Run the offline checks; return a list of failure descriptions."""
    failures = []
    for text, tc_type, expected in _NORMALIZER_CASES:
        got = normalize_expected(text, tc_type)
        if got != expected:
            failures.append(f"normalize_expected({text!r}, {tc_type!r}) = {got!r},"
                            f" want {expected!r}")

    gxx = shutil.which("g++")
    if gxx is None:
        if not quiet:
            print("selftest: g++ not found, skipped grader compile checks")
        return failures
    with tempfile.TemporaryDirectory(prefix="tc-grader-selftest-") as workdir:
        for case in _GRADER_CASES:
            parsed = {"definition": {"Class": case["class_name"],
                                     "Method signature": case["signature"]}}
            wrap = build_grader_wrap(parsed)
            if wrap is None:
                failures.append(f"{case['class_name']}: signature did not parse")
                continue
            source = wrap["wrap"]["prepend"]["text"] + case["user"] \
                + wrap["wrap"]["append"]["text"]
            slug = case["class_name"].lower()
            src = f"{workdir}/{slug}.cpp"
            binary = f"{workdir}/{slug}"
            with open(src, "w", encoding="utf-8") as handle:
                handle.write(source)
            compile_result = subprocess.run(
                [gxx, "-std=c++17", "-O2", "-o", binary, src],
                capture_output=True, text=True)
            if compile_result.returncode != 0:
                failures.append(f"{case['class_name']}: g++ failed:\n"
                                + compile_result.stderr)
                continue
            for stdin_text, expected in case["runs"]:
                run = subprocess.run([binary], input=stdin_text,
                                     capture_output=True, text=True, timeout=10)
                got = run.stdout.strip()
                if run.returncode != 0 or got != expected:
                    failures.append(
                        f"{case['class_name']}({stdin_text!r}): rc={run.returncode} "
                        f"stdout={got!r} want {expected!r} stderr={run.stderr.strip()!r}")
    if not quiet:
        print(f"selftest: {'FAILED' if failures else 'ok'}"
              f" ({len(_NORMALIZER_CASES)} normalizer cases,"
              f" {len(_GRADER_CASES)} grader programs)")
        for failure in failures:
            print("  - " + failure)
    return failures
