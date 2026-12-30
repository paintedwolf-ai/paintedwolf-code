"""Execute candidate unittest coverage inside the grading container."""
import argparse
import ast
import json
import pathlib
import sys
import subprocess
import unittest
from typing import TypedDict


class CandidateResult(TypedDict):
    run: int
    failures: int
    discovery_errors: int
    errors: int
    skipped: int
    expected_failures: int
    unexpected_successes: int


def same_node(left, right):
    return ast.dump(left, include_attributes=False) == ast.dump(right, include_attributes=False)


def _target_names(node):
    names = set()
    if isinstance(node, ast.Name):
        names.add(node.id)
    elif isinstance(node, (ast.Tuple, ast.List)):
        for elt in node.elts:
            names.update(_target_names(elt))
    elif isinstance(node, ast.Starred):
        names.update(_target_names(node.value))
    return names


def _bound_or_deleted_names(statement, *, top_level=True):
    names = set()
    if isinstance(statement, ast.Assign):
        for target in statement.targets:
            names.update(_target_names(target))
    elif isinstance(statement, (ast.AnnAssign, ast.AugAssign)):
        names.update(_target_names(statement.target))
    elif isinstance(statement, ast.Delete):
        for target in statement.targets:
            names.update(_target_names(target))
    elif isinstance(statement, (ast.Import, ast.ImportFrom)):
        for alias in statement.names:
            names.add(alias.asname or alias.name.split('.', 1)[0])
    elif isinstance(statement, (ast.ClassDef, ast.FunctionDef, ast.AsyncFunctionDef)):
        if not top_level:
            names.add(statement.name)
        return names
    elif isinstance(statement, ast.Lambda):
        return names
    elif isinstance(statement, (ast.For, ast.AsyncFor)):
        names.update(_target_names(statement.target))
    elif isinstance(statement, (ast.With, ast.AsyncWith)):
        for item in statement.items:
            if item.optional_vars is not None:
                names.update(_target_names(item.optional_vars))
    elif isinstance(statement, ast.ExceptHandler):
        if statement.name:
            names.add(statement.name)
    elif isinstance(statement, ast.NamedExpr):
        names.update(_target_names(statement.target))
    for child in ast.iter_child_nodes(statement):
        names.update(_bound_or_deleted_names(child, top_level=False))
    return names


def preserved_statements(original, candidate):
    cursor = 0
    for statement in original:
        if isinstance(statement, (ast.ClassDef, ast.FunctionDef, ast.AsyncFunctionDef)):
            definitions = [node for node in candidate if isinstance(node, (ast.ClassDef, ast.FunctionDef, ast.AsyncFunctionDef))
                           and node.name == statement.name]
            if len(definitions) != 1:
                return False
            if any(statement.name in _bound_or_deleted_names(node) for node in candidate):
                return False
        while cursor < len(candidate):
            current = candidate[cursor]
            cursor += 1
            if isinstance(statement, ast.ClassDef) and isinstance(current, ast.ClassDef):
                if statement.name != current.name:
                    continue
                original_header = {key: value for key, value in ast.iter_fields(statement) if key != 'body'}
                candidate_header = {key: value for key, value in ast.iter_fields(current) if key != 'body'}
                header_equal = same_node(ast.ClassDef(body=[], **original_header),
                                         ast.ClassDef(body=[], **candidate_header))
                if not header_equal or not preserved_statements(statement.body, current.body):
                    return False
                break
            if same_node(statement, current):
                break
        else:
            return False
    return True


def preserved_definitions(original, candidate):
    try:
        return preserved_statements(ast.parse(original).body, ast.parse(candidate).body)
    except (SyntaxError, ValueError, TypeError):
        return False


def changed_test_paths(root, baseline):
    return {path.relative_to(root).as_posix() for path in root.rglob('test*.py')
            if path.is_file() and (not (baseline / path.relative_to(root)).exists()
                or path.read_bytes() != (baseline / path.relative_to(root)).read_bytes())}


def tests_in(suite):
    for test in suite:
        if isinstance(test, unittest.TestSuite):
            yield from tests_in(test)
        else:
            yield test


def baseline_test_ids(baseline, pattern):
    result = subprocess.run([sys.executable, '-B', str(pathlib.Path(__file__).resolve()),
        '--list-tests', '--pattern', pattern], cwd=baseline, text=True, capture_output=True,
        check=True, timeout=10)
    return set(json.loads(result.stdout))


def mutate(root, baseline, mutation, default_limit, original_function):
    # Mutate only the disposable grading copy so subprocess-based tests see it too.
    if mutation:
        default = 8 if mutation == 'old-default' else default_limit
        key = '(-r["score"], r["name"])' if mutation == 'old-default' else '(r["score"], r["name"])'
        reverse = ', reverse=True' if mutation == 'reversed-ties' else ''
        body = (f'\ndef rank_profiles(records, limit={default}):\n'
                f'    return sorted(records, key=lambda r: {key}{reverse})[:limit]\n')
        target = root / 'ranking.py'
    elif original_function:
        module, function = original_function
        original = (baseline / (module + '.py')).read_text()
        body = (f'\n__original_namespace = {{}}\nexec({original!r}, __original_namespace)\n'
                f'{function} = __original_namespace[{function!r}]\n')
        target = root / (module + '.py')
    else:
        return
    with target.open('a') as stream:
        stream.write(body)


def execute(root, pattern, mutation=None, default_limit=8, baseline=None, new_only=False, original_function=None):
    root = root.resolve()
    sys.path.insert(0, str(root))
    mutate(root, baseline, mutation, default_limit, original_function)
    loader = unittest.TestLoader()
    suite = loader.discover(str(root), pattern=pattern)
    discovered = list(tests_in(suite))
    missing_baseline = 0
    if baseline is not None:
        existing = baseline_test_ids(baseline, pattern)
        discovered_ids = {test.id() for test in discovered}
        missing_baseline = len(existing - discovered_ids)
        if new_only:
            suite = unittest.TestSuite(test for test in discovered if test.id() not in existing)
    result = unittest.TextTestRunner(stream=sys.stderr).run(suite)
    return CandidateResult(
        run=result.testsRun, failures=len(result.failures),
        discovery_errors=len(loader.errors) + missing_baseline,
        errors=len(result.errors), skipped=len(result.skipped), expected_failures=len(result.expectedFailures),
        unexpected_successes=len(result.unexpectedSuccesses))


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--list-tests', action='store_true')
    parser.add_argument('--pattern', default='test*.py')
    parser.add_argument('--mutation', choices=['ascending', 'reversed-ties', 'old-default'])
    parser.add_argument('--default-limit', type=int, choices=[3, 8], default=8)
    parser.add_argument('--baseline', type=pathlib.Path)
    parser.add_argument('--new-only', action='store_true')
    parser.add_argument('--original-function', nargs=2, metavar=('MODULE', 'FUNCTION'))
    args = parser.parse_args()
    if args.list_tests:
        sys.path.insert(0, str(pathlib.Path.cwd()))
        suite = unittest.defaultTestLoader.discover(str(pathlib.Path.cwd()), pattern=args.pattern)
        print(json.dumps([test.id() for test in tests_in(suite)]))
    else:
        print(json.dumps(execute(pathlib.Path.cwd(), args.pattern, args.mutation, args.default_limit,
                                 args.baseline, args.new_only, args.original_function)))
