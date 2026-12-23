"""Host prerequisites of the runner suites, each named with the setup step that provides it."""
import argparse
from pathlib import Path
import shutil
import sys

ROOT = Path(__file__).resolve().parents[2]
REPOSITORY_TOOLS_STEP = "./task setup-dev -- --ci-inputs repository-tools"
FRONTEND_STEP = "./task setup-dev -- --frontend"
# Distinct from exit 1 (unhandled Python exception) and exit 2 (CLI usage error).
MISSING_TOOLS_EXIT_CODE = 10
# Provisioned packages -> commands the distribution suites require on PATH.
# Packages with an empty tuple are installed for metadata rehearsals rather than
# checked as commands.
REPOSITORY_TOOL_PACKAGES = {
    "linux": {
        "apt-utils": ("apt-ftparchive",),
        "aspell-en": (),
        "createrepo-c": ("createrepo_c",),
        # gpgv is only Recommended by gnupg and provision uses
        # --no-install-recommends; it comes from base apt.
        "gnupg": ("gpg", "gpgconf"),
        "libarchive-tools": ("bsdtar",),
        "lintian": (),
        "makepkg": ("makepkg",),
        "minisign": ("minisign",),
        "pacman-package-manager": ("repo-add",),
        "rpm": ("rpm", "rpmbuild", "rpmsign", "rpmkeys", "rpm2cpio"),
        "rpmlint": (),
    },
    "darwin": {
        "gnupg": ("gpg", "gpgv", "gpgconf"),
        "minisign": ("minisign",),
    },
}
# Base OS commands required by distribution suites but not provisioned by apt or
# Homebrew (dpkg-deb from dpkg, gpgv from base apt).
BASE_REPOSITORY_TOOLS = {
    "linux": ("dpkg-deb", "gpgv"),
    "darwin": (),
}


def repository_packages(platform=None):
    return tuple(REPOSITORY_TOOL_PACKAGES.get(sys.platform if platform is None else platform, ()))


def repository_tools(platform=None):
    target = sys.platform if platform is None else platform
    tools = list(BASE_REPOSITORY_TOOLS.get(target, ()))
    for commands in REPOSITORY_TOOL_PACKAGES.get(target, {}).values():
        tools.extend(commands)
    return tuple(tools)


REPOSITORY_TOOLS = {platform: repository_tools(platform) for platform in REPOSITORY_TOOL_PACKAGES}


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
    parser.add_argument("inputs", choices=["repository-tools", "repository-packages"])
    parser.add_argument("--platform", choices=sorted(REPOSITORY_TOOL_PACKAGES))
    args = parser.parse_args(argv)
    if args.inputs == "repository-packages":
        for package in repository_packages(args.platform):
            print(package)
        return 0
    missing = missing_tools(repository_tools(args.platform))
    if missing:
        print("missing repository tools: " + " ".join(missing))
    return MISSING_TOOLS_EXIT_CODE if missing else 0


if __name__ == "__main__":
    sys.exit(main())
