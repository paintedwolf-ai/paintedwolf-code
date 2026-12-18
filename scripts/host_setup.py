"""Host prerequisites of the runner suites, each named with the setup step that provides it."""
import argparse
from pathlib import Path
import shutil
import sys

ROOT = Path(__file__).resolve().parents[1]
REPOSITORY_TOOLS_STEP = "./task setup-dev -- --ci-inputs repository-tools"
FRONTEND_STEP = "./task setup-dev -- --frontend"
# Commands the distribution suites run; scripts/ci_policy/provision.sh repository-tools installs them.
REPOSITORY_TOOLS = {
    "linux": ("dpkg-deb", "apt-ftparchive", "rpm", "rpmbuild", "rpmsign", "rpmkeys", "rpm2cpio", "createrepo_c",
              "makepkg", "repo-add", "bsdtar", "gpg", "gpgv", "gpgconf", "minisign"),
    "darwin": ("gpg", "gpgv", "gpgconf", "minisign"),
}


class HostSetupRequired(AssertionError):
    """A suite needs host inputs that are missing; the message names the setup step that provides them."""

    def __init__(self, purpose, missing, step):
        self.missing, self.step = tuple(missing), step
        super().__init__(f"{purpose} require {', '.join(self.missing)}; run {step}")


def missing_tools(names):
    return [name for name in names if shutil.which(name) is None]


def require_repository_tools(purpose, *names):
    undeclared = set(names) - set(REPOSITORY_TOOLS.get(sys.platform, ()))
    if undeclared:
        raise ValueError(f"{', '.join(sorted(undeclared))} must be declared as {sys.platform} repository tools")
    missing = missing_tools(names)
    if missing:
        raise HostSetupRequired(purpose, missing, REPOSITORY_TOOLS_STEP)


def require_frontend(purpose):
    if not (ROOT / "lycaon-den" / "node_modules" / "yjs" / "package.json").is_file():
        raise HostSetupRequired(purpose, ["Den dependencies (lycaon-den/node_modules)"], FRONTEND_STEP)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("inputs", choices=["repository-tools"])
    parser.parse_args(argv)
    missing = missing_tools(REPOSITORY_TOOLS.get(sys.platform, ()))
    if missing:
        print("missing repository tools: " + " ".join(missing))
    return 1 if missing else 0


if __name__ == "__main__":
    sys.exit(main())
