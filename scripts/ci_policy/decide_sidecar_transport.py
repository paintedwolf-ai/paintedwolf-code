"""Publish and restore the exact main workflow's prepared Bialy artifact."""

import argparse
import http.client
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import tempfile
import time
from urllib import parse, request
import zipfile
import zlib

from ci_policy import decide_sidecar
from ci_policy.download import download_file


REPOSITORY = "paintedwolf-ai/paintedwolf-code"
REPOSITORY_ID = 1389583107
WORKFLOW_ID = 378815308
WORKFLOW_PATH = ".github/workflows/build-caches.yml"
API_ROOT = f"https://api.github.com/repos/{REPOSITORY}/actions"
PAGE_SIZE = 8
RUN_LIMIT = 4
JSON_LIMIT = 1 << 20
ARCHIVE_LIMIT = 256 << 20
PAYLOAD_LIMIT = 384 << 20
MANIFEST_LIMIT = 64 << 10
CHUNK_SIZE = 1 << 20
SHA256 = re.compile(r"[0-9a-f]{64}")
GIT_SHA = re.compile(r"[0-9a-f]{40}")
IMAGE_PART = re.compile(r"[A-Za-z0-9._-]+")


def checkout_inputs(root, env):
    runner_os, arch, image_os, version = (env[k] for k in ("RUNNER_OS", "RUNNER_ARCH", "ImageOS", "ImageVersion"))
    _, features = decide_sidecar.PLATFORMS[runner_os, arch, image_os]
    if env.get("GITHUB_REPOSITORY") != REPOSITORY or not IMAGE_PART.fullmatch(version):
        raise ValueError("unsupported repository or image")
    source = decide_sidecar.source_digest(root, "HEAD")
    image = f"{image_os}/{version}"
    return f"prepared-bialy-v1-{image_os}-{arch}-{version}-{source}", image, features


def valid_id(value):
    return type(value) is int and value > 0


def from_main(run):
    return (run.get("head_branch") == "main" and GIT_SHA.fullmatch(run.get("head_sha") or ""))


def artifact_run(artifact, name):
    run = artifact.get("workflow_run") or {}
    digest = artifact.get("digest") or ""
    if (artifact.get("name") == name and artifact.get("expired") is False
            and valid_id(artifact.get("id"))
            and valid_id(artifact.get("size_in_bytes")) and artifact["size_in_bytes"] <= ARCHIVE_LIMIT
            and digest.startswith("sha256:") and SHA256.fullmatch(digest[7:])
            and valid_id(run.get("id")) and from_main(run)
            and run.get("repository_id") == REPOSITORY_ID and run.get("head_repository_id") == REPOSITORY_ID):
        return run
    return None


def trusted_run(metadata, run):
    return (run.get("id") == metadata["id"] and run.get("workflow_id") == WORKFLOW_ID
            and run.get("path") == WORKFLOW_PATH and from_main(run) and run["head_sha"] == metadata["head_sha"]
            and (run.get("repository") or {}).get("id") == REPOSITORY_ID
            and (run.get("head_repository") or {}).get("id") == REPOSITORY_ID
            and run.get("event") == "push" and run.get("status") == "completed"
            and run.get("conclusion") == "success")


def select_artifact(api, name):
    query = parse.urlencode({"name": name, "per_page": PAGE_SIZE})
    verified = {}
    for artifact in api.json(f"artifacts?{query}")["artifacts"][:PAGE_SIZE]:
        metadata = artifact_run(artifact, name)
        if metadata is None:
            continue
        run_id = metadata["id"]
        if run_id not in verified:
            if len(verified) == RUN_LIMIT:
                continue
            verified[run_id] = api.json(f"runs/{run_id}")
        if trusted_run(metadata, verified[run_id]):
            return artifact
    return None


class NoRedirect(request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class ActionsAPI:
    def __init__(self, token):
        self.headers = {
            "Authorization": f"Bearer {token}",
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28",
        }
        self.opener = request.build_opener(NoRedirect())

    def open(self, endpoint):
        return self.opener.open(request.Request(f"{API_ROOT}/{endpoint}", headers=self.headers), timeout=10)

    def json(self, endpoint):
        with self.open(endpoint) as response:
            raw = response.read(JSON_LIMIT + 1)
        if len(raw) > JSON_LIMIT:
            raise ValueError("oversized Actions metadata")
        return json.loads(raw)

    def download(self, artifact_id, destination, *, sleep=time.sleep, monotonic=time.monotonic, jitter=None):
        artifact_url = f"{API_ROOT}/artifacts/{artifact_id}/zip"
        deadline = monotonic() + 45.0
        signed_url = None

        def open_artifact(timeout):
            nonlocal signed_url
            if signed_url is None:
                try:
                    return self.opener.open(request.Request(artifact_url, headers=self.headers), timeout=timeout)
                except request.HTTPError as redirect:
                    if redirect.code != 302:
                        raise
                    with redirect:
                        location = redirect.headers.get("Location", "")
                        target = parse.urlparse(location)
                        if target.scheme != "https" or not target.hostname or target.username is not None:
                            raise
                        signed_url = location
                remaining = deadline - monotonic()
                if remaining <= 0:
                    raise TimeoutError("Actions archive exceeded its transfer bound")
                timeout = min(10.0, remaining)
            # The signed asset server needs no API token and must not receive it.
            return self.opener.open(signed_url, timeout=timeout)

        download_file(
            artifact_url,
            destination,
            max_bytes=ARCHIVE_LIMIT,
            socket_timeout=10.0,
            total_timeout=max(0.0, deadline - monotonic()),
            max_attempts=4,
            chunk_size=CHUNK_SIZE,
            open_response=open_artifact,
            sleep=sleep,
            monotonic=monotonic,
            jitter=jitter,
        )


def manifest(path, features, expected_tree):
    value = json.loads((path / "manifest.json").read_text())
    key = value["key"]
    if not SHA256.fullmatch(key) or value["producer"]["tree"] != expected_tree:
        raise ValueError("prepared payload has unexpected source provenance")
    decide_sidecar.check(path, key, features)
    return key


def extract(archive_path, artifact, assets, features, expected_tree):
    if decide_sidecar.file_digest(archive_path) != artifact["digest"][7:]:
        raise ValueError("Actions archive did not match its service digest")
    names = {"manifest.json", *decide_sidecar.expected_files(features)}
    with zipfile.ZipFile(archive_path) as archive:
        entries = archive.infolist()
        if (len(entries) != len(names) or {entry.filename for entry in entries} != names
                or any(stat.S_IFMT(entry.external_attr >> 16) not in (0, stat.S_IFREG) for entry in entries)
                or sum(entry.file_size for entry in entries) > PAYLOAD_LIMIT
                or archive.getinfo("manifest.json").file_size > MANIFEST_LIMIT):
            raise ValueError("invalid prepared archive members")
        assets.mkdir(mode=0o700)
        for entry in entries:
            with archive.open(entry) as source, (assets / entry.filename).open("xb") as target:
                shutil.copyfileobj(source, target)
    return manifest(assets, features, expected_tree)


def git_tree(root, sha):
    return decide_sidecar.output(["git", "rev-parse", "--verify", f"{sha}^{{tree}}"], root).decode().strip()


def restore(api, name, image, features, root, temp_root):
    artifact = select_artifact(api, name)
    if artifact is None:
        return {}
    expected_tree = git_tree(root, artifact["workflow_run"]["head_sha"])
    started = time.monotonic()
    with tempfile.TemporaryDirectory(prefix="prepared-bialy-download-", dir=temp_root) as temp:
        private = Path(temp)
        archive = private / "artifact.zip"
        api.download(artifact["id"], archive)
        assets = private / "assets"
        key = extract(archive, artifact, assets, features, expected_tree)
        with tempfile.TemporaryDirectory(prefix=".prepared-bialy-", dir=temp_root) as staging:
            staging = Path(staging)
            assets.rename(staging / key)
            prepared = staging.with_name(staging.name[1:])
            staging.rename(prepared)
        print(f"Prepared Bialy artifact {artifact['id']} from run {artifact['workflow_run']['id']}, "
              f"{archive.stat().st_size} bytes, {time.monotonic() - started:.2f}s download and validation")
    return {"path": prepared, "image": image}


def publication(root, assets, env):
    sha = env["GITHUB_SHA"]
    head = decide_sidecar.output(["git", "rev-parse", "HEAD"], root).decode().strip()
    if not GIT_SHA.fullmatch(sha) or head != sha:
        return {}
    name, _, features = checkout_inputs(root, env)
    path, = assets.iterdir()
    key = manifest(path, features, git_tree(root, sha))
    if path.name != key or {entry.name for entry in path.iterdir()} != {
            "manifest.json", *decide_sidecar.expected_files(features)}:
        return {}
    return {"name": name, "path": path}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("publish", "restore"))
    parser.add_argument("directory", type=Path)
    args = parser.parse_args()
    root = Path.cwd()
    env = os.environ
    try:
        if args.mode == "publish":
            if env.get("GITHUB_EVENT_NAME") != "push" or env.get("GITHUB_REF") != "refs/heads/main":
                return
            outputs = publication(root, args.directory, env)
        else:
            name, image, features = checkout_inputs(root, env)
            outputs = restore(ActionsAPI(env["GH_TOKEN"]), name, image, features, root, args.directory)
        if outputs:
            with open(env["GITHUB_OUTPUT"], "a") as target:
                for name, value in outputs.items():
                    target.write(f"{name}={value}\n")
        elif args.mode == "restore":
            print("Prepared Bialy artifact unavailable")
    except (AttributeError, EOFError, KeyError, OSError, RuntimeError, TypeError, ValueError,
            http.client.HTTPException, subprocess.SubprocessError, zipfile.BadZipFile, zlib.error):
        # A failed optimization leaves the normal native build available.
        print("Prepared Bialy artifact unavailable")


if __name__ == "__main__":
    main()
