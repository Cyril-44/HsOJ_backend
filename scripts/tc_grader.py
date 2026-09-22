"""Grader + starter-template generation for TopCoder archive imports.

TopCoder problems are imported as plain traditional problems.  The judge
semantics (read the parameter lines from stdin, call the solution class,
print the return value) live inside a grader split across the problem's
wrap fragments: the prepend carries the stdin helpers, the user source in
the middle defines the solution class, and the append owns main() — so
main always sees the complete type.  Neither fragment is shown to users;
users only get the starter template.
"""

import re

TC_TYPE_MAP = {
    "int":      {"cpp": "int",                "parse": "int"},
    "int[]":    {"cpp": "vector<int>",        "parse": "list<int>"},
    "long":     {"cpp": "long long",          "parse": "long long"},
    "long[]":   {"cpp": "vector<long long>",  "parse": "list<long long>"},
    "String":   {"cpp": "string",             "parse": "string"},
    "String[]": {"cpp": "vector<string>",     "parse": "list<string>"},
    "double":   {"cpp": "double",             "parse": "double"},
    "double[]": {"cpp": "vector<double>",     "parse": "list<double>"},
    "bool":     {"cpp": "bool",               "parse": "int"},
    "char":     {"cpp": "char",               "parse": "string"},
}

SIGNATURE_PATTERN = re.compile(
    r"\s*([A-Za-z0-9_\[\]]+)\s+([A-Za-z0-9_]+)\s*\((.*)\)\s*$", re.S)

USER_RETURNS = {
    "int": "0", "long": "0", "long long": "0", "double": "0",
    "String": '""', "bool": "false", "char": r"'\0'",
}


def parse_signature(signature):
    """Return (return_type, method_name, [(type, name), ...]) or None."""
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
        "class {cn} {{\n  public:\n"
        "    {ret} {m}({params}) {{\n"
        "        // TODO: solve\n"
        "        return {fallback};\n"
        "    }}\n}};\n"
    ).format(cn=class_name, ret=ret_cpp, m=method, params=rendered, fallback=fallback)


PREPEND = r"""// --- HsOJ grader helpers (prepended; not visible to users) ---
#include <bits/stdc++.h>
using namespace std;

static string __tc_line() {
    string __line;
    getline(cin, __line);
    return __line;
}

static string __tc_trim(const string &__s) {
    size_t __a = __s.find_first_not_of(" \t\r");
    if (__a == string::npos) return "";
    size_t __b = __s.find_last_not_of(" \t\r");
    return __s.substr(__a, __b - __a + 1);
}

static string __tc_unquote(const string &__s) {
    string __t = __tc_trim(__s);
    if (__t.size() >= 2 && __t.front() == '"' && __t.back() == '"')
        return __t.substr(1, __t.size() - 2);
    return __t;
}

static long long __tc_to_ll(const string &__s) {
    return stoll(__tc_trim(__s));
}

static int __tc_to_int(const string &__s) {
    return (int)__tc_to_ll(__s);
}

static double __tc_to_double(const string &__s) {
    return stod(__tc_trim(__s));
}

template <typename T>
static T __tc_scalar(const string &__s) {
    if constexpr (is_same_v<T, string>) return __tc_unquote(__s);
    else if constexpr (is_same_v<T, double>) return stod(__tc_trim(__s));
    else if constexpr (is_same_v<T, long long>) return stoll(__tc_trim(__s));
    else if constexpr (is_arithmetic_v<T>) return (T)stoll(__tc_trim(__s));
    else return __tc_trim(__s);
}

template <typename T>
static vector<T> __tc_read_list(const string &__s) {
    vector<T> __out;
    string __t = __tc_trim(__s);
    if (!__t.empty() && __t.front() == '{') __t = __t.substr(1);
    if (!__t.empty() && __t.back() == '}') __t.pop_back();
    string __cur;
    bool __in_q = false;
    for (char __c : __t) {
        if (__c == '"') { __in_q = !__in_q; __cur += __c; continue; }
        if (__c == ',' && !__in_q) {
            if (!__tc_trim(__cur).empty()) __out.push_back(__tc_scalar<T>(__cur));
            __cur.clear();
            continue;
        }
        __cur += __c;
    }
    if (!__tc_trim(__cur).empty()) __out.push_back(__tc_scalar<T>(__cur));
    return __out;
}
// --- end grader helpers ---
"""


def append_main(class_name, parsed_signature):
    """main() over the now-complete solution class."""
    ret, method, params = parsed_signature

    def read_expr(tc_type, name):
        kind = TC_TYPE_MAP.get(tc_type, {}).get("parse", "string")
        if kind.startswith("list<"):
            inner = kind[len("list<"):-1]
            return f"{name} = __tc_read_list<{inner}>(__tc_line());"
        if kind == "int":
            return f"{name} = __tc_to_int(__tc_line());"
        if kind == "long long":
            return f"{name} = __tc_to_ll(__tc_line());"
        if kind == "double":
            return f"{name} = __tc_to_double(__tc_line());"
        return f"{name} = __tc_unquote(__tc_line());"  # string / char

    decls = "\n    ".join(f"{cpp_type(t)} {n};" for t, n in params)
    reads = "\n    ".join(read_expr(t, n) for t, n in params) or "// no parameters"
    call_args = ", ".join(n for _, n in params)
    ret_cpp = cpp_type(ret)
    if ret_cpp.startswith("vector"):
        print_stmt = (
            'cout << "{";\n'
            "    for (size_t __i = 0; __i < __result.size(); ++__i)\n"
            '        cout << (__i ? "," : "") << __result[__i];\n'
            '    cout << "}";'
        )
    else:
        print_stmt = "cout << __result;"
    return (
        "// --- HsOJ grader main (appended after the user source) ---\n"
        "int main() {\n"
        f"    {decls}\n"
        f"    {reads}\n"
        f"    {class_name} __sol;\n"
        f"    auto __result = __sol.{method}({call_args});\n"
        f"    {print_stmt}\n"
        "    cout << endl;\n"
        "    return 0;\n"
        "}\n"
        "// --- end grader main ---\n"
    )


def build_languages(parsed, cpp_options="-O2"):
    """TopCoder problems are traditional problems judged as C++: one pinned
    C++ family (11-23, -O2), each version carrying the user starter
    template without main (the grader provides it)."""
    definition = parsed.get("definition") or {}
    class_name = definition.get("Class", "Solution")
    parsed_signature = parse_signature(definition.get("Method signature", ""))
    template = user_template(class_name, parsed_signature) if parsed_signature else ""
    return [{"language": "cpp", "version": version,
             "options": cpp_options, "template": template}
            for version in ("11", "14", "17", "20", "23")]


def build_grader_wrap(parsed):
    """The typeConfig wrap entry: helpers before the user source, main
    after it.  Never exposed to users (readers see only wrap presence)."""
    definition = parsed.get("definition") or {}
    class_name = definition.get("Class", "Solution")
    parsed_signature = parse_signature(definition.get("Method signature", ""))
    if not parsed_signature:
        return None
    return {"wrap": {
        "prepend": {"text": PREPEND},
        "append": {"text": append_main(class_name, parsed_signature)},
    }}
