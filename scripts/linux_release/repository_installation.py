"""Serve and install disposable signed repository fixtures in isolated apt and dnf roots."""

from __future__ import annotations

from contextlib import contextmanager
from functools import partial
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
import os
from pathlib import Path
import ssl
import subprocess
import threading

from .openpgp import selection


APT_SIGNATURE_REFUSAL_MARKERS = (
    "no_pubkey",
    "badsig",
    "expkeysig",
    "revkeysig",
    "signature verification failed",
    "signatures couldn't be verified",
)
DNF_SIGNATURE_REFUSAL_MARKERS = (
    "gpg signature verification error",
    "bad gpg signature",
    "gpg check failed",
    "public key for",
)


class PackageManagerRefusal(subprocess.CalledProcessError):
    """Typed refusal raised only when apt or dnf rejects repository metadata or package signatures."""

    def __init__(self, returncode: int, cmd, *, detail: str, reason: str = "signature_refused", output=None, stderr=None):
        super().__init__(returncode, cmd, output=output, stderr=stderr)
        self.detail = detail
        self.reason = reason

    def __str__(self) -> str:
        return f"{super().__str__()}: {self.detail}"


def _signature_refusal_detail(manager: str, exc: subprocess.CalledProcessError) -> str | None:
    markers = APT_SIGNATURE_REFUSAL_MARKERS if manager == "apt" else DNF_SIGNATURE_REFUSAL_MARKERS
    chunks = []
    for stream in (exc.stderr, exc.output):
        if isinstance(stream, bytes):
            chunks.append(stream.decode("utf-8", errors="replace"))
        elif isinstance(stream, str):
            chunks.append(stream)
    for line in "\n".join(chunks).splitlines():
        lowered = line.lower()
        if any(marker in lowered for marker in markers):
            return line.strip()
    return None


class RepositoryTLSServer(ThreadingHTTPServer):
    def shutdown_request(self, request):
        # Strict package managers distinguish close_notify from a truncated TLS response.
        try:
            request.settimeout(2)
            request = request.unwrap()
        except OSError:
            # A disconnected client cannot acknowledge the shutdown.
            pass
        finally:
            super().shutdown_request(request)


@contextmanager
def serve(work: Path):
    directory = work / "origin"
    directory.mkdir()
    certificate, private = work / "fixture-tls.crt", work / "fixture-tls.key"
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                    "-subj", "/CN=Painted Wolf repository fixture", "-addext",
                    "subjectAltName=IP:127.0.0.1", "-keyout", str(private), "-out", str(certificate)],
                   stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, check=True)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    context.load_cert_chain(certificate, private)
    server = RepositoryTLSServer(("127.0.0.1", 0), partial(SimpleHTTPRequestHandler, directory=str(directory)))
    server.socket = context.wrap_socket(server.socket, server_side=True)
    thread = threading.Thread(target=server.serve_forever)
    thread.start()
    try:
        yield "https://127.0.0.1:" + str(server.server_port), certificate
    finally:
        server.shutdown()
        server.server_close()
        thread.join()


def restore_owner(root: Path):
    subprocess.run(["sudo", "-n", "chown", "-R", f"{os.getuid()}:{os.getgid()}", "--", str(root)], check=True)
    homes = {path.parent for pattern in ["pubring.kbx", "pubring.gpg"] for path in root.rglob(pattern)}
    for home in homes:
        subprocess.run(["sudo", "-n", "gpgconf", "--homedir", str(home), "--kill", "gpg-agent"], check=True)


def apt(root: Path, repository: str, certificate: Path | None, catalog: Path, package: str, version: str):
    root.mkdir(exist_ok=True)
    for name in ["etc/apt/apt.conf.d", "etc/apt/preferences.d", "etc/apt/sources.list.d", "var/lib/dpkg",
                 "var/lib/apt/lists/partial", "var/cache/apt/archives/partial", "var/log/apt"]:
        (root / name).mkdir(parents=True, exist_ok=True)
    status = root / "var/lib/dpkg/status"
    status.touch(exist_ok=True)
    _, public = selection(catalog, True)
    (root / "etc/apt/sources.list.d/fixture.sources").write_text(
        f"Types: deb\nURIs: {repository}/\nSuites: preview\nComponents: main\nSigned-By: {public}\n")
    architecture = subprocess.check_output(["dpkg", "--print-architecture"], text=True).strip()
    if architecture not in {"amd64", "arm64"}:
        raise ValueError("unsupported isolated apt fixture architecture")
    config = root / "apt.conf"
    tls = f'Acquire::https::CaInfo "{certificate}";' if certificate is not None else ""
    config.write_text(f"""Dir::Etc "{root}/etc/apt";
Dir::State "{root}/var/lib/apt";
Dir::State::status "{status}";
Dir::Cache "{root}/var/cache/apt";
Dir::Log "{root}/var/log/apt";
APT::Sandbox::User "root";
APT::Architecture "{architecture}";
APT::Architectures {{ "{architecture}"; }};
{tls}
DPkg::Options {{ "--root={root}"; "--log={root}/dpkg.log"; }};
""")
    command = ["sudo", "-n", "env", "APT_CONFIG=" + str(config), "apt-get", "--assume-yes",
               "-o", "Acquire::Retries=0", "-o", "APT::Update::Error-Mode=any",
               "--no-install-recommends"]
    refusal: PackageManagerRefusal | None = None
    try:
        # Clear cached APT index files so rapid consecutive generations published within
        # the same 1-second HTTP Last-Modified window never hit a stale 304 Not Modified.
        lists_dir = root / "var/lib/apt/lists"
        for entry in lists_dir.iterdir():
            if entry.is_file():
                entry.unlink()
        try:
            subprocess.run([*command, "update"], check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            action = ["upgrade"] if (root / "usr/share" / package / "value").exists() else ["install", package]
            subprocess.run([*command, *action], check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        except subprocess.CalledProcessError as exc:
            detail = _signature_refusal_detail("apt", exc)
            if detail is not None:
                refusal = PackageManagerRefusal(
                    exc.returncode, exc.cmd, detail=detail, output=exc.output, stderr=exc.stderr,
                )
            else:
                raise
    finally:
        restore_owner(root)
    if refusal is not None:
        raise refusal
    value = subprocess.check_output(["dpkg-query", "--admindir=" + str(root / "var/lib/dpkg"),
                                     "--show", "--showformat=${Package} ${Version}", package], text=True)
    if value != package + " " + version + "-1":
        raise ValueError("isolated apt upgrade selected the wrong package version")
    if (root / "usr/share" / package / "value").read_text() != version + "\n":
        raise ValueError("isolated apt upgrade installed the wrong payload")


def dnf(root: Path, mirrorlist: str, certificate: Path | None, catalog: Path, package: str, version: str):
    root.mkdir(exist_ok=True)
    for name in ["repos", "vars", "cache", "persist", "logs"]:
        (root / name).mkdir(exist_ok=True)
    _, public = selection(catalog, True)
    config = root / "dnf.conf"
    tls = f"sslcacert={certificate}" if certificate is not None else ""
    config.write_text(f"""[main]
plugins=0
install_weak_deps=False
reposdir={root}/repos
varsdir={root}/vars
cachedir={root}/cache
persistdir={root}/persist
logdir={root}/logs
gpgcheck=1
repo_gpgcheck=1
[paintedwolf-fixture]
name=Disposable Painted Wolf Code repository fixture
mirrorlist={mirrorlist}
{tls}
sslverify=1
gpgkey={public.as_uri()}
enabled=1
metadata_expire=0
""")
    action = "upgrade" if (root / "usr/share" / package / "value").exists() else "install"
    command = ["sudo", "-n", "dnf", "--config", str(config), "--installroot", str(root),
               "--releasever=0", "--refresh", "--assumeyes", action, package]
    refusal: PackageManagerRefusal | None = None
    try:
        try:
            subprocess.run(command, check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        except subprocess.CalledProcessError as exc:
            detail = _signature_refusal_detail("dnf", exc)
            if detail is not None:
                refusal = PackageManagerRefusal(
                    exc.returncode, exc.cmd, detail=detail, output=exc.output, stderr=exc.stderr,
                )
            else:
                raise
    finally:
        restore_owner(root)
    if refusal is not None:
        raise refusal
    value = subprocess.check_output(["sudo", "-n", "rpm", "--root", str(root), "-q", "--qf",
                                     "%{NAME} %{VERSION}-%{RELEASE}", package], text=True)
    if value != package + " " + version + "-1":
        raise ValueError("isolated dnf upgrade selected the wrong package version")
    if (root / "usr/share" / package / "value").read_text() != version + "\n":
        raise ValueError("isolated dnf upgrade installed the wrong payload")
