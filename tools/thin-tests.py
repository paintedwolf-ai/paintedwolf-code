#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.11,<3.15"
# dependencies = [
#   "tree-sitter==0.25.2", "tree-sitter-go==0.25.0",
#   "tree-sitter-typescript==0.23.2", "tree-sitter-python==0.25.0",
# ]
# ///
"""Review tracked Go, TypeScript/TSX and Python tests without running them.

Run from a Git checkout: uv run tools/thin-tests.py [paths...] [--json]
Review question: if this check disappeared, what rule would go unchecked?
Remove redundant checks. For a gap, exercise the rule across relevant inputs
and assert observable outcomes. An incident alone does not justify a thin test.

echo: a checked literal also occurs in the call producing the checked value
source: substring search on a likely source file
wording: text assertions on prose, errors, prompts or rendered copy
token: substring search for a single word or identifier
phrase: other phrase searches (including legitimate content checks)
incident: incident marker with one recognized check and no explicit loop
existence: a lone symbol or membership check with no explicit loop

Findings never affect exit status. Local assignments are followed approximately,
without interprocedural or control-flow analysis. Check helpers and contracts
before drawing conclusions. The incident filter uses names and adjacent comments.
"""

import argparse
import json
import re
import subprocess
import sys
from collections import Counter
from pathlib import Path

import tree_sitter_go as go
import tree_sitter_python as py
import tree_sitter_typescript as ts
from tree_sitter import Language, Parser, Query, QueryCursor

LANGS = {
    "go": go.language,
    "py": py.language,
    "ts": ts.language_typescript,
    "tsx": ts.language_tsx,
}
INCIDENT = re.compile(
    r"regression|repro(?:duce[rs]?)?\b|(?:bug|issue|fixes|pr)\s*#?\d+|#\d{3,}", re.I
)
READ = re.compile(
    r"\b(?:ReadFile|readFileSync|readFile|read_text|read_bytes|open)\s*\("
)
SOURCE = re.compile(r"\.(?:go|tsx?|jsx?|py|rs|sh|css|ya?ml|toml|svelte|vue)['`\"]")
PROSE = re.compile(
    r"Error\(\)|message\b|prompt|instructions?\b|textContent|innerText|tooltip|description\b|\.stderr\b",
    re.I,
)
STRINGS = {
    "string",
    "interpreted_string_literal",
    "raw_string_literal",
    "template_string",
}
LOOPS = {"for_statement", "for_in_statement", "while_statement", "list_comprehension"}


def text(node):
    return node.text.decode() if node else ""


def walk(root):
    stack = [root]
    while stack:
        node = stack.pop()
        yield node
        if node.type not in STRINGS:
            stack.extend(reversed(node.named_children))


def tests(tree, query):
    for node in QueryCursor(query).captures(tree.root_node).get("test", []):
        if node.type == "call_expression":
            if text(node.child_by_field_name("function")) not in (
                "it",
                "test",
                "it.only",
                "test.only",
            ):
                continue
            args = node.child_by_field_name("arguments").named_children
            if len(args) < 2 or args[1].type not in (
                "arrow_function",
                "function_expression",
            ):
                continue
            name, body = text(args[0]), args[1].child_by_field_name("body")
        else:
            name = text(node.child_by_field_name("name"))
            if not name.startswith(("Test", "test_")):
                continue
            body = node.child_by_field_name("body")
        if body:
            yield node, name, body


def predicates(body, lang):
    """Only inspect failure conditions or assertion operands, never diagnostics."""
    for node in walk(body):
        if lang == "go" and node.type == "if_statement":
            block = node.child_by_field_name("consequence")
            if re.search(r"\.(?:Fatalf?|Errorf?|FailNow|Fail)\(", text(block)):
                yield node.child_by_field_name("condition")
        elif node.type == "assert_statement" and node.named_children:
            yield node.named_children[0]
        elif node.type in ("call", "call_expression"):
            fn = text(node.child_by_field_name("function"))
            if re.match(r"^(?:self\.assert\w+|(?:assert|require)\.\w+)$", fn):
                yield node
            elif fn.startswith("expect(") and re.search(r"\.to\w+$", fn):
                yield node


def origins(body):
    """Track source reads and prose values through local bindings in lexical order."""
    bindings = {}
    for node in walk(body):
        if node.type not in (
            "short_var_declaration",
            "assignment_statement",
            "assignment",
            "variable_declarator",
            "var_spec",
        ):
            continue
        lhs = node.child_by_field_name("left") or node.child_by_field_name("name")
        rhs = node.child_by_field_name("right") or node.child_by_field_name("value")
        if not lhs or not rhs:
            continue
        key = text(lhs).split(",")[0].strip()
        if key.isidentifier():
            bindings.setdefault(key, []).append((node.end_byte, rhs))
    return bindings


def evidence(expr, bindings, depth=0):
    value = text(expr)
    tags = set()
    if READ.search(value):
        tags.add("read")
    for part in walk(expr):
        if part.type in STRINGS and SOURCE.search(text(part)):
            tags.add("path")
        elif part.type in ("identifier", "field_identifier", "property_identifier"):
            if depth == 0 and PROSE.search(text(part)):
                tags.add("prose")
            if depth < 5 and part.type == "identifier":
                for end, rhs in reversed(bindings.get(text(part), ())):
                    if end <= expr.start_byte:
                        tags.update(evidence(rhs, bindings, depth + 1))
                        break
    if depth == 0 and ".Error()" in value:
        tags.add("prose")
    return tags


def classify(expr, bindings):
    value = text(expr)
    comparison = re.search(
        r"Contains|HasPrefix|HasSuffix|MatchString|Index\(|\.includes\(|"
        r"\.match\(|\.test\(|assert(?:Not)?(?:In|Regex)|"
        r"to(?:Contain|Match(?!Object)|HaveTextContent|Throw|BeInTheDocument)|ByText\(",
        value,
    )
    if expr.type == "comparison_operator" and " in " in value:
        comparison = True
    if not (comparison or re.search(r"==|!=|Equal|toBe\(|assertRaisesRegex", value)):
        return
    tags = evidence(expr, bindings)
    if comparison and {"path", "read"} <= tags:
        return "source"
    literals = [
        text(n)[1:-1]
        for n in walk(expr)
        if n.type in STRINGS
        and n.parent.type not in ("pair", "subscript", "index_expression")
    ]
    if not any(literals):
        return
    if (
        re.search(r"\.to(?:Be|Equal|StrictEqual)\(\s*[^'`\"\s]", value)
        and "ByText(" not in value
    ):
        return
    if "prose" in tags or re.search(
        r"ByText\(|toHaveTextContent|toThrow\(|assertRaisesRegex", value
    ):
        return "wording"
    if comparison and any(
        re.search(r"[a-zA-Z]{2,}\s+[a-zA-Z]{2,}", s) for s in literals
    ):
        return "phrase"
    if comparison and any(re.fullmatch(r"[A-Za-z_][\w-]*", item) for item in literals):
        return "token"


def echoes_input(check, bindings):
    """Look for the same literal in an assertion and a direct producer call."""
    expected = {
        text(n)[1:-1] for n in walk(check) if n.type in STRINGS and len(text(n)) >= 5
    }
    if not expected:
        return False
    for item in walk(check):
        if item.type != "identifier":
            continue
        for end, rhs in reversed(bindings.get(text(item), ())):
            if end > check.start_byte:
                continue
            if any(
                n.type in STRINGS
                and n.parent.type in ("argument_list", "arguments")
                and text(n)[1:-1] in expected
                for n in walk(rhs)
            ):
                return True
            break
    return False


def inspect_test(node, name, body, lang):
    checks = [p for p in predicates(body, lang) if p]
    if not checks:
        return
    bindings = origins(body)
    for check in checks:
        kind = classify(check, bindings)
        if kind:
            yield kind, check, len(checks)
            if echoes_input(check, bindings):
                yield "echo", check, len(checks)
    if len(checks) != 1 or any(n.type in LOOPS for n in walk(body)):
        return
    value = text(checks[0])
    if re.search(
        r"\b(?:hasattr|assertIn|assertNotIn|LookupField|FieldByName|MethodByName|"
        r"HasField|toHaveProperty|toBeDefined|toBeInTheDocument)\(",
        value,
    ):
        yield "existence", checks[0], 1
    prev = node.prev_named_sibling
    comment = ""
    while (
        prev
        and prev.type == "comment"
        and prev.end_point.row + 1 == node.start_point.row
    ):
        comment += " " + text(prev)
        node, prev = prev, prev.prev_named_sibling
    if INCIDENT.search(name + comment):
        yield "incident", checks[0], 1


def main():
    cli = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    cli.add_argument(
        "paths", nargs="*", help="Git pathspecs relative to current directory"
    )
    cli.add_argument(
        "--kind",
        choices=[
            "echo",
            "source",
            "wording",
            "phrase",
            "token",
            "incident",
            "existence",
        ],
        action="append",
        help="restrict to one or more categories (repeatable)",
    )
    cli.add_argument("--json", action="store_true", help="emit a JSON array")
    cli.add_argument(
        "--single",
        action="store_true",
        help="show tests with just one recognized assertion or failure condition",
    )
    args = cli.parse_args()
    parsers = {}
    for lang, factory in LANGS.items():
        language = Language(factory())
        target = {"py": "function_definition", "go": "function_declaration"}.get(
            lang, "call_expression"
        )
        pattern = f"({target}) @test"
        if lang.startswith("ts"):
            pattern = '((call_expression function: (_) @fn) @test (#match? @fn "^(it|test)([.]only)?$"))'
        parsers[lang] = Parser(language), Query(language, pattern)
    paths = (
        subprocess.check_output(["git", "ls-files", "-z", "--", *args.paths])
        .decode()
        .split("\0")
    )
    rows = []
    files = count = skipped = partial = 0
    for path in paths:
        file = Path(path)
        if not (
            file.name.endswith(
                (
                    "_test.go",
                    "_test.py",
                    ".test.ts",
                    ".test.tsx",
                    ".spec.ts",
                    ".spec.tsx",
                )
            )
            or file.name.startswith("test_")
            and file.suffix == ".py"
        ):
            continue
        if {"third_party", "vendor", "testdata", "node_modules"} & set(file.parts):
            continue
        lang = file.suffix[1:]
        parser, query = parsers[lang]
        if file.is_symlink() or not file.is_file():
            print(f"Unavailable: {file}", file=sys.stderr)
            continue
        tree = parser.parse(file.read_bytes())
        if tree.root_node.has_error:
            partial += 1
        files += 1
        for node, name, body in tests(tree, query):
            if node.has_error:
                skipped += 1
                continue
            count += 1
            for kind, check, total in inspect_test(node, name, body, lang):
                if args.single and total != 1:
                    continue
                if not args.kind or kind in args.kind:
                    rows.append(
                        dict(
                            path=path,
                            line=check.start_point.row + 1,
                            test=name,
                            kind=kind,
                            recognized_checks=total,
                            expression=" ".join(text(check).split())[:240],
                        )
                    )
    rows.sort(key=lambda r: (r["kind"], r["path"], r["line"]))
    if args.json:
        print(json.dumps(rows, indent=2))
    else:
        if rows:
            print(
                "What rule would go unchecked after removal? If there is a gap, exercise"
                " the logic across cases and check outcomes.",
                file=sys.stderr,
            )
        for row in rows:
            print(
                "{path}:{line} [{kind}] {test} ({recognized_checks} checks)\n  {expression}".format(
                    **row
                )
            )
    print(
        f"{files} files, {count} tests, {partial} partially parsed files, {skipped} tests skipped, {len(rows)} findings",
        dict(Counter(r["kind"] for r in rows)),
        file=sys.stderr,
    )


if __name__ == "__main__":
    main()
