"""Own application controls and resource release while preserving host tools and provider credentials."""
import os
import shutil
import subprocess
import sys


def application_environment(overrides=None):
    environment = {name: value for name, value in os.environ.items()
                   if not name.startswith('LYCAON_')}
    environment.update({'LYCAON_DEV': '1', 'LYCAON_HARNESS': '1',
                        'LYCAON_COMMAND_PATH': environment.get('PATH', ''),
                        'LYCAON_LLM_MOCK': '0', 'LYCAON_LLM_MANUAL': '0'})
    environment.update(overrides or {})
    return environment


def sidecar_overrides(app, root, *, manual_mode, config_root=None, engine_root=None):
    """Bind a sidecar to its own configuration, loopback endpoint and provider mode."""
    return {
        "LYCAON_CONFIG_DIR": str(app.config),
        "LYCAON_CONFIG_ROOT": str(config_root or root / "lycaon"),
        "LYCAON_ENGINE_ROOT": str(engine_root or root / "lycaon-den/src-tauri/engine-root"),
        "LYCAON_ADDR": f"127.0.0.1:{app.port}",
        "LYCAON_API_TOKEN": app.token,
        "LYCAON_DEV": "1",
        "LYCAON_HARNESS": "1",
        "LYCAON_LOG_LEVEL": "debug",
        "LYCAON_LLM_MOCK": manual_mode,
        "LYCAON_LLM_MANUAL": manual_mode,
    }


def release_external_resource(capture, source):
    subprocess.run([str(source / '.bin/lycaon-debug'), 'eval', 'tool-usage',
                    '--release-resources', str(capture)], check=True,
                   env=application_environment())


def require_launcher_runtime():
    for name in ('jq', 'node'):
        if shutil.which(name) is None:
            raise RuntimeError('Missing evaluation prerequisite: ' + name)
    try:
        subprocess.run(['node', '-e', "require('node:net'); require('node:fs');"],
                       check=True, capture_output=True, text=True)
    except (OSError, subprocess.CalledProcessError) as error:
        raise RuntimeError('The evaluation Node runtime cannot load node:net and node:fs; '
                           'use the supported Node runtime from .node-version on PATH.') from error


def isolated_command(command, source):
    return [sys.executable, str(source / 'scripts/coordinator-benchmark/application_environment.py'),
            '--', *command]


if __name__ == '__main__':
    if sys.argv[1:] == ['--check-prerequisites']:
        require_launcher_runtime()
        raise SystemExit(0)
    if len(sys.argv) < 3 or sys.argv[1] != '--':
        raise SystemExit('usage: application_environment.py -- COMMAND [ARG ...]')
    os.execvpe(sys.argv[2], sys.argv[2:], application_environment())
