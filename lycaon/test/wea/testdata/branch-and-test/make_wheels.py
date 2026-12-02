"""Build two local distributions for the dependency-resolution fixture."""
from pathlib import Path
from zipfile import ZipFile


def write_wheel(version):
    name = "branch_test_api"
    package = f"{name}-{version}"
    info = f"{package}.dist-info"
    files = {
        f"{name}.py": f"API_VERSION = {version!r}\n",
        f"{info}/METADATA": f"Metadata-Version: 2.1\nName: branch-test-api\nVersion: {version}\n",
        f"{info}/WHEEL": "Wheel-Version: 1.0\nGenerator: qualification\nRoot-Is-Purelib: true\nTag: py3-none-any\n",
    }
    record = f"{info}/RECORD"
    files[record] = "".join(f"{path},,\n" for path in [*files, record])
    with ZipFile(Path("wheels") / f"{package}-py3-none-any.whl", "w") as wheel:
        for path, data in files.items():
            wheel.writestr(path, data)


if __name__ == "__main__":
    Path("wheels").mkdir(exist_ok=True)
    for version in ("1.0", "2.0"):
        write_wheel(version)
