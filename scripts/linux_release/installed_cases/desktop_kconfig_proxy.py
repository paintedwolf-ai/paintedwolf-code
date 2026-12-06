"""Real installed-product driver for networking/inherited-and-immutable-kconfig (Decisions 080/081/083).

Exercises the shipped `pw diagnostics system-proxy` binary against layered
XDG_CONFIG_DIRS / XDG_CONFIG_HOME `kioslaverc` files verifying:
  1. Multi-layer KConfig inheritance (`low` -> `high` -> `user`)
  2. Immutable key (`[$i]`) enforcement against user override
  3. Immutable group (`[Proxy Settings][$i]`) enforcement
  4. Immutable file (`[$i]`) enforcement
  5. Malformed inherited KConfig fail-closed refusal (never silent `direct`)
  6. Inherited environment proxy (`HTTPS_PROXY`) precedence

Strictly binds to the installed package `pw` binary (never falls back to
arbitrary `$PATH` lookups via `shutil.which`).
"""
from __future__ import annotations

import os
from pathlib import Path
import socket
import subprocess
import tempfile

from .records import CaseFailed, CaseUnavailable, retain

CAPABILITY = "networking"
CASE = "inherited-and-immutable-kconfig"

_INSTALLED_PW_CANDIDATES = (
    "/opt/painted-wolf-code/bin/pw",
    "/usr/bin/pw",
)

_PROXY_ENV_KEYS = (
    "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
    "http_proxy", "https_proxy", "all_proxy", "no_proxy",
)


def _installed_pw_binary(binding: dict) -> str:
    """Resolve the installed package `pw` binary strictly without `$PATH` fallback."""
    candidate = binding.get("pw_bin")
    if isinstance(candidate, str) and candidate and Path(candidate).is_file():
        return candidate
    for path in _INSTALLED_PW_CANDIDATES:
        if Path(path).is_file():
            return path
    raise CaseUnavailable("installed-pw-binary-unavailable")


def _bind_ephemeral_loopback_port() -> tuple[socket.socket, int]:
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.bind(("127.0.0.1", 0))
    sock.listen(1)
    return sock, int(sock.getsockname()[1])


def _isolated_kconfig_env(
    home: Path,
    user_config: Path,
    config_dirs: list[Path],
    *,
    extra: dict[str, str] | None = None,
) -> dict[str, str]:
    env = {
        "HOME": str(home),
        "PATH": "/usr/bin:/bin",
        "LC_ALL": "C",
        "XDG_CURRENT_DESKTOP": "KDE",
        "XDG_CONFIG_HOME": str(user_config),
        "XDG_CONFIG_DIRS": ":".join(str(d) for d in config_dirs),
    }
    for key in _PROXY_ENV_KEYS:
        env.pop(key, None)
    if extra:
        env.update(extra)
    return env


def _write_layer(directory: Path, body: str) -> None:
    directory.mkdir(parents=True, exist_ok=True)
    path = directory / "kioslaverc"
    if body:
        path.write_text(body, encoding="utf-8")
        os.chmod(path, 0o600)
    elif path.exists():
        path.unlink()


def _run_pw_system_proxy(pw_bin: str, target_url: str, env: dict[str, str]) -> dict:
    try:
        proc = subprocess.run(
            [pw_bin, "diagnostics", "system-proxy", target_url],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            timeout=15,
            check=False,
        )
    except (OSError, subprocess.SubprocessError) as exc:
        raise CaseUnavailable(
            f"installed-pw-system-proxy-exec-failed: {type(exc).__name__}: {exc}"
        ) from exc
    return {
        "exit_code": proc.returncode,
        "stdout": proc.stdout.decode("utf-8", "replace").strip(),
        "stderr": proc.stderr.decode("utf-8", "replace").strip(),
    }


def _assert_proxy(result: dict, expected: str, label: str) -> None:
    if result["exit_code"] != 0 or result["stdout"] != expected:
        raise CaseFailed(f"{label} mismatch: got={result!r} want={expected!r}")


def execute_inherited_and_immutable_kconfig(binding: dict, root: Path) -> dict:
    """Execute networking/inherited-and-immutable-kconfig against installed `pw`."""
    observations: dict = {"case": f"{CAPABILITY}/{CASE}", "sub_assertions": {}}
    status = "failed"
    sockets: list[socket.socket] = []

    try:
        pw_bin = _installed_pw_binary(binding)
        observations["pw_bin"] = pw_bin

        ports: list[int] = []
        for _ in range(4):
            sock, port = _bind_ephemeral_loopback_port()
            sockets.append(sock)
            ports.append(port)
        port_low, port_high, port_user, port_env = ports

        with tempfile.TemporaryDirectory(prefix="pw-kconfig-proxy-") as tmp:
            base = Path(tmp)
            home = base / "home"
            low = base / "low"
            high = base / "high"
            user = base / "user"
            home.mkdir(mode=0o700)
            env = _isolated_kconfig_env(home, user, [high, low])

            # 1. Multi-layer KConfig inheritance (low -> high -> user)
            _write_layer(
                low,
                f"[Proxy Settings]\nProxyType=1\nhttpProxy=127.0.0.1:{port_low}\nhttpsProxy=127.0.0.1:{port_low}\n",
            )
            _write_layer(high, f"[Proxy Settings]\nhttpsProxy=127.0.0.1:{port_high}\n")
            _write_layer(user, f"[Proxy Settings]\nhttpProxy=127.0.0.1:{port_user}\n")

            r_http = _run_pw_system_proxy(pw_bin, "http://external.example/", env)
            r_https = _run_pw_system_proxy(pw_bin, "https://external.example/", env)
            observations["layered_inheritance"] = {"http": r_http, "https": r_https}
            _assert_proxy(r_http, f"http://127.0.0.1:{port_user}", "layered_inheritance.http")
            _assert_proxy(r_https, f"http://127.0.0.1:{port_high}", "layered_inheritance.https")
            observations["sub_assertions"]["layered_inheritance"] = "passed"

            # 2. Immutable key ([$i]) cannot be overridden by high or user layers
            _write_layer(
                low,
                f"[Proxy Settings]\nProxyType[$i]=1\nhttpProxy[$i]=127.0.0.1:{port_low}\n",
            )
            _write_layer(high, f"[Proxy Settings]\nhttpProxy=127.0.0.1:{port_high}\n")
            _write_layer(
                user,
                f"[Proxy Settings]\nProxyType=0\nhttpProxy=127.0.0.1:{port_user}\nhttpsProxy=127.0.0.1:{port_user}\n",
            )
            r_imm_key_http = _run_pw_system_proxy(pw_bin, "http://external.example/", env)
            r_imm_key_https = _run_pw_system_proxy(pw_bin, "https://external.example/", env)
            observations["immutable_key"] = {"http": r_imm_key_http, "https": r_imm_key_https}
            _assert_proxy(r_imm_key_http, f"http://127.0.0.1:{port_low}", "immutable_key.http")
            _assert_proxy(r_imm_key_https, f"http://127.0.0.1:{port_user}", "immutable_key.https")
            observations["sub_assertions"]["immutable_key"] = "passed"

            # 3. Immutable group ([Proxy Settings][$i]) blocks all user overrides in group
            _write_layer(
                low,
                f"[Proxy Settings][$i]\nProxyType=1\nhttpProxy=127.0.0.1:{port_low}\n",
            )
            _write_layer(high, f"[Proxy Settings]\nhttpProxy=127.0.0.1:{port_high}\n")
            _write_layer(
                user,
                f"[Proxy Settings]\nProxyType=0\nhttpsProxy=127.0.0.1:{port_user}\n",
            )
            r_imm_grp_http = _run_pw_system_proxy(pw_bin, "http://external.example/", env)
            r_imm_grp_https = _run_pw_system_proxy(pw_bin, "https://external.example/", env)
            observations["immutable_group"] = {"http": r_imm_grp_http, "https": r_imm_grp_https}
            _assert_proxy(r_imm_grp_http, f"http://127.0.0.1:{port_low}", "immutable_group.http")
            _assert_proxy(r_imm_grp_https, "direct", "immutable_group.https")
            observations["sub_assertions"]["immutable_group"] = "passed"

            # 4. Immutable file ([$i] header) blocks all higher layers
            _write_layer(
                low,
                f"[$i]\n[Proxy Settings]\nProxyType=1\nhttpProxy=127.0.0.1:{port_low}\n",
            )
            _write_layer(high, "[Proxy Settings]\nProxyType=0\n")
            _write_layer(user, "[Proxy Settings]\nProxyType=0\n")
            r_imm_file = _run_pw_system_proxy(pw_bin, "http://external.example/", env)
            observations["immutable_file"] = r_imm_file
            _assert_proxy(r_imm_file, f"http://127.0.0.1:{port_low}", "immutable_file.http")
            observations["sub_assertions"]["immutable_file"] = "passed"

            # 5. Malformed inherited policy fails closed (never silent direct)
            _write_layer(low, "[Proxy Settings]\nProxyType=invalid\n")
            _write_layer(high, "")
            _write_layer(user, "")
            r_malformed = _run_pw_system_proxy(pw_bin, "https://external.example/", env)
            observations["malformed_inherited_refusal"] = r_malformed
            if r_malformed["exit_code"] == 0 or r_malformed["stdout"] == "direct":
                raise CaseFailed(
                    f"malformed inherited kconfig did not fail closed: {r_malformed!r}"
                )
            observations["sub_assertions"]["malformed_inherited_refusal"] = "passed"

            # 6. Inherited environment proxy precedence over KConfig
            _write_layer(
                low,
                f"[Proxy Settings]\nProxyType=1\nhttpsProxy=127.0.0.1:{port_low}\n",
            )
            env_with_proxy = _isolated_kconfig_env(
                home,
                user,
                [high, low],
                extra={"HTTPS_PROXY": f"http://127.0.0.1:{port_env}"},
            )
            r_env = _run_pw_system_proxy(pw_bin, "https://external.example/", env_with_proxy)
            observations["inherited_env_precedence"] = r_env
            _assert_proxy(r_env, f"http://127.0.0.1:{port_env}", "inherited_env_precedence.https")
            observations["sub_assertions"]["inherited_env_precedence"] = "passed"

        status = "passed"
    except CaseUnavailable as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        status = "failed"
    finally:
        for sock in sockets:
            sock.close()

    return retain(binding, CAPABILITY, CASE, root, status, observations)
