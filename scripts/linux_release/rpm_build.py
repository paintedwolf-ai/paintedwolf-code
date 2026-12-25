"""Build tree shared by disposable RPM builders."""

from pathlib import Path


def prepare_tree(top: Path, *, exist_ok: bool = False) -> None:
    for name in ("BUILD", "RPMS", "SOURCES", "SPECS", "SRPMS", "BUILDROOT"):
        (top / name).mkdir(parents=True, exist_ok=exist_ok)
