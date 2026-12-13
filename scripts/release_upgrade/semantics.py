"""Use a separately authenticated signed engine to read the stopped GUI's profile."""
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import urllib.request

from release_upgrade.process import read_json, wait_for


def owned_endpoint(child, config, expected):
    if child.poll() is not None:
        raise ValueError("signed semantic reader exited before readiness")
    record = read_json(config / "daemon.json")
    if not isinstance(record, dict) or record.get("pid") != child.pid:
        return None
    port = record.get("port")
    if type(port) is not int or not 1 <= port <= 65535:
        raise ValueError("signed semantic reader registered an invalid port")
    base = f"http://127.0.0.1:{port}"
    client = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    try:
        with client.open(base + "/health", timeout=2) as response:
            health = json.load(response)
    except OSError:
        return None
    if not isinstance(health, dict) or health.get("status") != "ok":
        return None
    if any(health.get(key) != expected[key] for key in ("version", "schema_version")):
        raise ValueError("semantic reader differs from the observed GUI engine version or schema")
    return base


def verify_semantics(config: Path, fixture: Path, observed: dict, evidence: Path, phase: str, *, published: bool):
    if config.parts[-2:] != (".config", "paintedwolf"):
        raise ValueError("signed semantic reader requires the release account profile")
    token = secrets.token_urlsafe(32)
    env = {**os.environ, "HOME": str(config.parent.parent), "LYCAON_ADDR": "127.0.0.1:0",
           "LYCAON_LLM_MOCK": "1", "NO_PROXY": "127.0.0.1,localhost", "no_proxy": "127.0.0.1,localhost"}
    command = [observed["engine_executable"], "serve", "--db", str(config / "store.db")]
    with (evidence / f"semantics-{phase}.log").open("xb") as log:
        child = subprocess.Popen(command, stdin=subprocess.DEVNULL, stdout=log, stderr=log,
                                 env={**env, "LYCAON_API_TOKEN": token})
        try:
            base = wait_for("signed semantic reader did not open the retained profile",
                            lambda: owned_endpoint(child, config, observed["health"]))
            verifier = Path(__file__).resolve().parents[1] / "upgrade-corpus-semantics.py"
            mode = "verify-published" if published else "verify"
            subprocess.run([sys.executable, str(verifier), mode, "--base", base, "--token-stdin",
                            "--fixture", str(fixture), "--config-dir", str(config)], input=token.encode(),
                           stdout=log, stderr=log, check=True, timeout=120, env=env)
        finally:
            if child.poll() is None:
                child.terminate()
            try:
                child.wait(timeout=15)
            except subprocess.TimeoutExpired:
                child.kill()
                child.wait(timeout=5)
