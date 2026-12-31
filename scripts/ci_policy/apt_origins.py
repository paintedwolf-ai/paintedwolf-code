"""Refresh and install Ubuntu packages on CI runners, moving off an unreachable archive origin."""
import argparse
from concurrent.futures import ThreadPoolExecutor, TimeoutError as ResolveTimeout
from contextlib import contextmanager
import os
from pathlib import Path
import re
import socket
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit

APT_ROOT = Path(os.environ.get("PW_APT_ROOT", "/etc/apt"))
ATTEMPT_SECONDS = 100
RESOLVE_SECONDS = 10
APT_GET = ["env", "DEBIAN_FRONTEND=noninteractive", "apt-get"]
OPTIONS = ["-o", "Acquire::Retries=1", "-o", "Acquire::http::Timeout=10", "-o", "Acquire::https::Timeout=10"]
# Every origin serves the same suites, and apt checks them against the Ubuntu archive keys.
FAMILIES = {
    "archive": r"mirror\+file:/etc/apt/apt-mirrors\.txt|https?://(?:azure\.)?archive\.ubuntu\.com/ubuntu"
               r"|https://mirrors\.edge\.kernel\.org/ubuntu|https://mirrors\.ocf\.berkeley\.edu/ubuntu",
    "security": r"https?://security\.ubuntu\.com/ubuntu",
    "ports": r"https?://ports\.ubuntu\.com/ubuntu-ports|https://mirrors\.ocf\.berkeley\.edu/ubuntu-ports"
             r"|https://mirror\.us\.leaseweb\.net/ubuntu-ports",
}
ORIGIN = re.compile("(?:" + "|".join(f"(?P<{name}>{pattern})" for name, pattern in FAMILIES.items()) + r")(?=/|\s|$)")
# Fallbacks after the runner's configured origin: Canonical, then mirrors outside ubuntu.com
# for when the runner cannot resolve or reach ubuntu.com hosts.
STAGES = [
    ("Canonical's archive", {"archive": "https://archive.ubuntu.com/ubuntu",
                             "security": "https://security.ubuntu.com/ubuntu",
                             "ports": "https://ports.ubuntu.com/ubuntu-ports"}),
    ("an Ubuntu mirror outside ubuntu.com", {"archive": "https://mirrors.edge.kernel.org/ubuntu",
                                             "security": "https://mirrors.edge.kernel.org/ubuntu",
                                             "ports": "https://mirrors.ocf.berkeley.edu/ubuntu-ports"}),
    ("a second Ubuntu mirror outside ubuntu.com", {"archive": "https://mirrors.ocf.berkeley.edu/ubuntu",
                                                   "security": "https://mirrors.ocf.berkeley.edu/ubuntu",
                                                   "ports": "https://mirror.us.leaseweb.net/ubuntu-ports"}),
]
UBUNTU_HOSTS = {"azure.archive.ubuntu.com"} | {urlsplit(uri).hostname for _, origins in STAGES for uri in origins.values()}
FAILED_URI = re.compile(r"^(?:Err:\d+|[WE]: Failed to fetch)\s+(\S+)", re.MULTILINE)
PACKAGE = re.compile(r"[a-z0-9][a-z0-9+.-]*")
next_stage = 0


def apt_get(*arguments):
    """Bound index and archive acquisition to one mirror attempt."""
    command = ["sudo", "timeout", "--kill-after=10s", f"{ATTEMPT_SECONDS}s", *APT_GET, *OPTIONS, *arguments]
    result = subprocess.run(command, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    sys.stdout.write(result.stdout)
    sys.stdout.flush()
    return result


def ubuntu_failures(output):
    """Index URIs on Ubuntu origins that apt could not fetch; other repositories stay warnings."""
    failed = []
    for uri in FAILED_URI.findall(output):
        host = uri.split("://", 1)[-1].split("/", 1)[0]
        if uri.startswith("mirror+file:") or host in UBUNTU_HOSTS:
            failed.append(uri)
    return failed


def source_files():
    directory = APT_ROOT / "sources.list.d"
    paths = [APT_ROOT / "sources.list", *sorted(directory.glob("*.list")), *sorted(directory.glob("*.sources"))]
    return [path for path in paths if path.is_file() and not path.is_symlink()]


LIST_ENTRY = re.compile(r"^(\s*(?:deb|deb-src)\s+(?:\[[^\]]*\]\s+)?)(\S+)(.*)$")
URI_TOKEN = re.compile(r"\S+")


def is_ubuntu_uri(uri):
    """Whether a single active APT URI token starts with a managed Ubuntu origin family."""
    return ORIGIN.match(uri) is not None


def rewrite_uri_token(uri, origins):
    """Rewrite a single URI token only when its start matches a managed Ubuntu origin."""
    match = ORIGIN.match(uri)
    return origins[match.lastgroup] + uri[match.end():] if match else uri


def rewrite_uri_tokens(text, origins):
    """Rewrite managed Ubuntu URI tokens in whitespace-separated text, leaving all other tokens intact."""
    return URI_TOKEN.sub(lambda match: rewrite_uri_token(match.group(0), origins), text)


def parse_list_line(raw):
    """Parse one .list line into (body, ending, code, hash_sep, comment, match, uri_or_none)."""
    body = raw.rstrip("\r\n")
    ending = raw[len(body):]
    code, hash_sep, comment = body.partition("#")
    match = LIST_ENTRY.match(code)
    uri = match.group(2) if match and is_ubuntu_uri(match.group(2)) else None
    return body, ending, code, hash_sep, comment, match, uri


def filter_list_entries(text):
    """Return only active deb/deb-src lines targeting an Ubuntu origin, omitting comments and third-party entries."""
    kept = []
    for raw in text.splitlines():
        _, _, code, _, _, _, uri = parse_list_line(raw)
        if uri is not None:
            kept.append(code.strip())
    return "\n".join(kept) + "\n" if kept else ""


def rewrite_list_entries(text, origins):
    """Rewrite only active Ubuntu deb/deb-src URI tokens, leaving comments and third-party lines intact."""
    out = []
    for raw in text.splitlines(keepends=True):
        _, ending, _, hash_sep, comment, match, uri = parse_list_line(raw)
        if uri is not None:
            rewritten = rewrite_uri_token(uri, origins)
            out.append(f"{match.group(1)}{rewritten}{match.group(3)}{hash_sep}{comment}{ending}")
        else:
            out.append(raw)
    return "".join(out)


def iter_deb822_blocks(text):
    """Yield (is_stanza, raw_lines) chunks preserving blank-line separators verbatim."""
    block = []
    for raw in text.splitlines(keepends=True):
        if not raw.strip():
            if block:
                yield True, block
                block = []
            yield False, [raw]
        else:
            block.append(raw)
    if block:
        yield True, block


def parse_deb822_block(raw_lines):
    """Parse one Deb822 stanza into (enabled, ubuntu_uris, all_ubuntu, fields) using one shared interpretation."""
    fields = []
    for raw in raw_lines:
        body = raw.rstrip("\r\n")
        if body.startswith("#"):
            continue
        if body[0] in (" ", "\t"):
            if fields:
                fields[-1][1].append(body)
            continue
        name, sep, _ = body.partition(":")
        if sep:
            fields.append([name.strip(), [body]])
    enabled = True
    ubuntu_uris = []
    all_ubuntu = True
    for name, lines in fields:
        lower = name.lower()
        value = "\n".join([lines[0].partition(":")[2], *lines[1:]]).strip()
        if lower == "enabled" and value.lower() in ("no", "false", "0"):
            enabled = False
        elif lower == "uris":
            uris = value.split()
            ubuntu_uris = [uri for uri in uris if is_ubuntu_uri(uri)]
            all_ubuntu = len(ubuntu_uris) == len(uris)
    return enabled, ubuntu_uris, all_ubuntu, fields


def rewrite_deb822_stanzas(text, origins):
    """Rewrite only active Ubuntu URI tokens in enabled Deb822 stanzas, leaving all other text intact."""
    out = []
    for is_stanza, block in iter_deb822_blocks(text):
        if not is_stanza:
            out.extend(block)
            continue
        enabled, ubuntu_uris, _, _ = parse_deb822_block(block)
        if not enabled or not ubuntu_uris:
            out.extend(block)
            continue
        in_uris = False
        for raw in block:
            body = raw.rstrip("\r\n")
            ending = raw[len(body):]
            if body.startswith("#"):
                out.append(raw)
                continue
            if body[0] in (" ", "\t"):
                out.append((rewrite_uri_tokens(body, origins) + ending) if in_uris else raw)
                continue
            name, sep, value = body.partition(":")
            in_uris = bool(sep and name.strip().lower() == "uris")
            out.append(f"{name}:{rewrite_uri_tokens(value, origins)}{ending}" if in_uris else raw)
    return "".join(out)


def filter_deb822_stanzas(text):
    """Return only enabled Deb822 stanzas targeting Ubuntu URIs, preserving signing and source options."""
    kept = []
    for is_stanza, block in iter_deb822_blocks(text):
        if not is_stanza:
            continue
        enabled, ubuntu_uris, all_ubuntu, fields = parse_deb822_block(block)
        if not enabled or not ubuntu_uris:
            continue
        rendered = []
        for name, lines in fields:
            if name.lower() == "uris" and not all_ubuntu:
                rendered.append("URIs: " + " ".join(ubuntu_uris))
            else:
                rendered.extend(lines)
        kept.append("\n".join(rendered))
    return "\n\n".join(kept) + "\n" if kept else ""


def active_ubuntu_uris(path, text):
    """Return active Ubuntu URI tokens parsed from one source file."""
    uris = []
    if path.suffix == ".sources":
        for is_stanza, block in iter_deb822_blocks(text):
            if not is_stanza:
                continue
            enabled, ubuntu_uris, _, _ = parse_deb822_block(block)
            if enabled:
                uris.extend(ubuntu_uris)
    else:
        for raw in text.splitlines():
            _, _, _, _, _, _, uri = parse_list_line(raw)
            if uri is not None:
                uris.append(uri)
    return uris


def ubuntu_scoped_sources():
    """Active Ubuntu APT entries per source file; excludes comments, disabled stanzas, and third-party repos."""
    selected = []
    for path in source_files():
        text = path.read_text()
        filtered = filter_deb822_stanzas(text) if path.suffix == ".sources" else filter_list_entries(text)
        if filtered:
            selected.append((path, filtered))
    return selected


def origin_hosts():
    """Host groups apt needs for active Ubuntu URI tokens; a group resolves when any of its hosts does."""
    groups = set()
    for path in source_files():
        for uri in active_ubuntu_uris(path, path.read_text()):
            if uri.startswith("mirror+file:"):
                mirrors = APT_ROOT / "apt-mirrors.txt"
                lines = mirrors.read_text().splitlines() if mirrors.is_file() else []
                hosts = {urlsplit(line.split()[0]).hostname for line in lines if line.strip() and not line.startswith("#")}
                groups.add(frozenset(host for host in hosts if host))
            else:
                groups.add(frozenset([urlsplit(uri).hostname]))
    return groups


def unresolved():
    """Ubuntu origin host groups whose names cannot be resolved, checked concurrently with a bound."""
    groups = origin_hosts()
    hosts = sorted(set().union(*groups)) if groups else []
    pool = ThreadPoolExecutor(max_workers=max(len(hosts), 1))
    lookups = {host: pool.submit(socket.getaddrinfo, host, 443, type=socket.SOCK_STREAM) for host in hosts}
    deadline = time.monotonic() + RESOLVE_SECONDS
    resolved = set()
    for host, lookup in lookups.items():
        try:
            lookup.result(timeout=max(deadline - time.monotonic(), 0))
            resolved.add(host)
        except (OSError, ResolveTimeout):
            pass
    pool.shutdown(wait=False, cancel_futures=True)
    return sorted(" or ".join(sorted(group)) for group in groups if not group & resolved)


def write(path, text):
    if os.access(path, os.W_OK):
        path.write_text(text)
    else:
        subprocess.run(["sudo", "tee", str(path)], input=text, text=True, stdout=subprocess.DEVNULL, check=True)


def use_stage(index):
    """Point active Ubuntu sources at one fallback stage; returns the rewritten files."""
    label, origins = STAGES[index]
    changed = []
    for path in source_files():
        text = path.read_text()
        replacement = rewrite_deb822_stanzas(text, origins) if path.suffix == ".sources" else rewrite_list_entries(text, origins)
        if replacement != text:
            write(path, replacement)
            changed.append(path)
    if changed:
        print(f"Ubuntu package origin moved to {label}: " + ", ".join(map(str, changed)), flush=True)
    return changed


def fail_over():
    """Move to the next stage that changes active Ubuntu sources; False once none remain."""
    global next_stage
    while next_stage < len(STAGES):
        next_stage += 1
        if use_stage(next_stage - 1):
            return True
    return False


@contextmanager
def ubuntu_update_scope():
    """Scope apt-get update to active Ubuntu entries so unrelated third-party repositories cannot fail it.

    When APT_ROOT contains no recognized active Ubuntu entries, omit source overrides explicitly.
    """
    selected = ubuntu_scoped_sources()
    if not selected:
        yield ()
        return
    with tempfile.TemporaryDirectory(prefix="apt-ubuntu-sources-") as directory:
        root = Path(directory)
        parts = root / "sources.list.d"
        parts.mkdir(mode=0o755)
        os.chmod(root, 0o755)
        main_list = root / "sources.list"
        main_list.write_text("")
        os.chmod(main_list, 0o644)
        for path, filtered in selected:
            target = main_list if path == APT_ROOT / "sources.list" else parts / path.name
            target.write_text(filtered)
            os.chmod(target, 0o644)
        yield (
            "-o", f"Dir::Etc::sourcelist={main_list}",
            "-o", f"Dir::Etc::sourceparts={parts}",
            "-o", "APT::Get::List-Cleanup=0",
        )


def update():
    """Refresh indexes, moving to the next fallback stage after an Ubuntu origin fails."""
    failures = []
    while True:
        dead = unresolved()
        if dead:
            failures.append(f"attempt {len(failures) + 1}: cannot resolve " + ", ".join(dead))
            print(f"Ubuntu package origin cannot be resolved: {', '.join(dead)}", flush=True)
        else:
            with ubuntu_update_scope() as scope:
                result = apt_get(*scope, "update")
            failed = ubuntu_failures(result.stdout)
            if result.returncode == 0 and not failed:
                return
            failures.append(f"attempt {len(failures) + 1}: exit {result.returncode}"
                            + (", failed " + " ".join(failed) if failed else ""))
        if not fail_over():
            raise RuntimeError("Ubuntu package indexes are unavailable: " + "; ".join(failures))


def install(packages, recommends=True):
    if any(not PACKAGE.fullmatch(name) for name in packages):
        raise ValueError("packages must be Debian package names")
    update()
    if not packages:
        return
    arguments = ["--yes", *([] if recommends else ["--no-install-recommends"]), "install", "--", *packages]
    fetch = ["--download-only", *arguments]
    result = apt_get(*fetch)
    if result.returncode:
        if (result.returncode == 124 or ubuntu_failures(result.stdout)) and fail_over():
            update()
            result = apt_get(*fetch)
        if result.returncode:
            raise RuntimeError(f"apt-get download failed with exit {result.returncode}")

    # Enter dpkg once, outside the mirror timeout, with the same dependency selection.
    result = subprocess.run(["sudo", *APT_GET, "--no-download", *arguments])
    if result.returncode:
        raise RuntimeError(f"apt-get install failed with exit {result.returncode}")


def fallback_uris(uri):
    """The same archive path on each fallback stage, after the URI itself."""
    match = ORIGIN.match(uri)
    if not match:
        return [uri]
    rest = uri[match.end():]
    result = [] if uri.startswith("mirror+file:") else [uri]
    for _, origins in STAGES:
        candidate = origins[match.lastgroup] + rest
        if candidate not in result:
            result.append(candidate)
    return result


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser("update")
    commands.add_parser("canonical")
    installer = commands.add_parser("install")
    installer.add_argument("--no-recommends", action="store_true")
    installer.add_argument("packages", nargs="*")
    args = parser.parse_args(argv)
    if args.command == "update":
        update()
    elif args.command == "canonical":
        use_stage(0)
    else:
        install(args.packages, recommends=not args.no_recommends)


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, ValueError, subprocess.CalledProcessError) as error:
        print(f"error: {error}", file=sys.stderr)
        sys.exit(1)
