"""Populate a fixture repository's scripts directory with the source-snapshot scripts.

Run as `python3 snapshot_fixture.py SOURCE_SCRIPTS FIXTURE_SCRIPTS [EXTRA...]` from fixtures in other languages.
"""

import ast
from pathlib import Path
import shutil
import sys

SNAPSHOT_SCRIPTS = ("test-source-snapshot.sh", "checkout-cache-dir.sh", "sha256.sh", "test-run-isolation.sh",
                    "test-run-lease.py", "digest-run-lock.sh", "artifact-paths.sh", "artifact_paths.py")


def imported_modules(path: Path, relative: Path) -> set[Path]:
    """Every module path an import in the file can name, function-level and conditional imports included."""
    names = set()
    for node in ast.walk(ast.parse(path.read_text(encoding="utf-8"), str(path))):
        if isinstance(node, ast.Import):
            names.update(tuple(alias.name.split(".")) for alias in node.names)
        elif isinstance(node, ast.ImportFrom):
            # A relative import starts from the importing file's package, one level up per extra dot.
            parts = relative.parent.parts
            base = list(parts[:len(parts) - node.level + 1]) if node.level else []
            base += node.module.split(".") if node.module else []
            names.add(tuple(base))
            # The imported names may be submodules rather than attributes.
            names.update(tuple(base + [alias.name]) for alias in node.names)
    modules = set()
    for name in names:
        # Importing a submodule imports every enclosing package first.
        for end in range(1, len(name) + 1):
            stem = Path(*name[:end])
            modules.update((stem.with_name(stem.name + ".py"), stem / "__init__.py"))
    return modules


def populate(source: Path, destination: Path, extra=()) -> None:
    """Copy the named scripts and the import closure of every Python file among them.

    The closure follows imports rather than a list, so a module reached only on a rare path is present too.
    """
    pending = []
    for name in (*SNAPSHOT_SCRIPTS, *extra):
        (destination / name).parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(source / name, destination / name)
        if name.endswith(".py"):
            pending.append(Path(name))
    seen = set(pending)
    while pending:
        current = pending.pop()
        for module in imported_modules(source / current, current):
            if module in seen or not (source / module).is_file():
                continue
            seen.add(module)
            pending.append(module)
            (destination / module).parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(source / module, destination / module)


if __name__ == "__main__":
    populate(Path(sys.argv[1]), Path(sys.argv[2]), sys.argv[3:])
