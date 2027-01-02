"""Shared batch-admission fixture: a disposable repository, fake task runner, and queue."""

import importlib.util
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unittest
import unittest.mock


SCRIPT = Path(__file__).resolve().parents[1].joinpath("test-execution.py")
spec = importlib.util.spec_from_file_location("batch_admission", SCRIPT)
execution = importlib.util.module_from_spec(spec)
spec.loader.exec_module(execution)


def _decode_stream(data):
    if data is None:
        return ""
    return data.decode("utf-8", errors="replace") if isinstance(data, bytes) else data


def clean_git_environment(extra=None):
    """Process environment with inherited GIT_* variables stripped and system/global Git config disabled."""
    env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    env.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
    if extra:
        env.update(extra)
    return env


def _has_open_pipes(process):
    return any(stream is not None and not stream.closed for stream in (process.stdout, process.stderr))


def _close_pipes(process):
    for stream in (process.stdout, process.stderr):
        if stream is not None and not stream.closed:
            stream.close()


DRAIN_MAX_BYTES = 65536


def _drain_stream(stream, *, max_bytes=DRAIN_MAX_BYTES):
    if stream is None or stream.closed:
        return ""
    chunks = []
    total = 0
    fd = stream.fileno()
    try:
        # The producer has exited. Descendants may still own a writer.
        os.set_blocking(fd, False)
        while total < max_bytes:
            try:
                chunk = os.read(fd, max_bytes - total)
            except BlockingIOError:
                break
            if not chunk:
                break
            chunks.append(chunk)
            total += len(chunk)
    finally:
        stream.close()
    return b"".join(chunks).decode("utf-8", errors="replace")


def _capture_exited_output(process):
    """Collect available output from an exited process without blocking on descendants holding pipes."""
    if os.name == "nt":
        try:
            out, err = process.communicate(timeout=1)
        except subprocess.TimeoutExpired as exc:
            out, err = exc.output, exc.stderr
            _close_pipes(process)
        return _decode_stream(out)[:DRAIN_MAX_BYTES].strip(), _decode_stream(err)[:DRAIN_MAX_BYTES].strip()
    process.wait()
    return _drain_stream(process.stdout).strip(), _drain_stream(process.stderr).strip()


def _signal_process(process, sig, *, process_group=False):
    try:
        if process_group and os.name != "nt":
            os.killpg(process.pid, sig)
        else:
            process.send_signal(sig)
    except ProcessLookupError:
        pass


def reap_process(process, *, timeout=5, process_group=False):
    """Terminate if still running and reap without blocking on descendants that inherited pipes."""
    if process.poll() is None:
        _signal_process(process, signal.SIGTERM, process_group=process_group)
    try:
        process.wait(timeout=timeout)
    except subprocess.TimeoutExpired:
        _signal_process(process, signal.SIGKILL, process_group=process_group)
        process.wait()
    finally:
        _close_pipes(process)


def await_state(test_case, predicate, *, processes=(), describe=None, interval=0.01):
    """Wait until `predicate()` holds, failing immediately if any watched process exits first."""
    watched = tuple(processes)
    while not predicate():
        for process in watched:
            if process.poll() is not None:
                if predicate():
                    return
                stdout, stderr = _capture_exited_output(process)
                details = [f"child pid={process.pid} exited with status {process.returncode} before expected state"]
                if describe is not None:
                    details.append(f"state: {describe()}")
                if stderr:
                    details.append(f"stderr:\n{stderr}")
                if stdout:
                    details.append(f"stdout:\n{stdout}")
                test_case.fail("\n".join(details))
        time.sleep(interval)


def write_fixture_gitengine_pin(repo: Path, git_version="9.9.9", lfs_version="9.8.7", sha256="0" * 64):
    """Write a self-contained gitengine pin manifest independent of the live repository pin."""
    pin = repo / "lycaon" / "config" / "gitengine" / "pin.yaml"
    pin.parent.mkdir(parents=True, exist_ok=True)
    lines = [
        f'git_version: "{git_version}"',
        f'lfs_version: "{lfs_version}"',
        "platforms:",
    ]
    for plat in ("darwin-arm64", "linux-amd64", "linux-arm64"):
        lines.extend([
            f"  {plat}:",
            '    url: "https://example.invalid/git.tar.gz"',
            '    build: "fixture.1"',
            f'    reported_version: "{git_version}"',
            f'    sha256: "{sha256}"',
            '    git: "bin/git"',
            '    lfs: "bin/git-lfs"',
            '    exec_path: "libexec/git-core"',
        ])
    pin.write_text("\n".join(lines) + "\n", encoding="utf-8")
    return pin


def stage_fixture_gitengine(repo: Path, git_version="9.9.9", lfs_version="9.8.7", bin_git_version=None):
    """Stage a self-contained pin manifest and matching executable git/git-lfs stubs."""
    write_fixture_gitengine_pin(repo, git_version=git_version, lfs_version=lfs_version)
    base = repo / "lycaon-den" / "src-tauri" / "engine-root" / "gitengine"
    (base / "bin").mkdir(parents=True, exist_ok=True)
    (base / "libexec" / "git-core").mkdir(parents=True, exist_ok=True)
    reported = bin_git_version or git_version
    for name, out in (("git", f"git version {reported}"), ("git-lfs", f"git-lfs/{lfs_version} (fixture)")):
        tool = base / "bin" / name
        tool.write_text(f"#!/bin/sh\necho '{out}'\n", encoding="utf-8")
        tool.chmod(0o755)
    return base


class GoFixture(unittest.TestCase):
    """A private queue must never maintain the enclosing verification run's caches."""

    def go_fixture_environment(self):
        return {
            "GOCACHE": str(self.root / "go-cache"),
            "GOMODCACHE": str(self.root / "go-mod"),
            "GOTMPDIR": str(self.host_temp),
            "PW_HOST_TMPDIR": str(self.host_temp),
        }

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="verification-fixture-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.host_temp = self.root / "host-temp"
        self.host_temp.mkdir()
        self.enterContext(unittest.mock.patch.dict(os.environ, self.go_fixture_environment()))


@unittest.skipIf(os.name == "nt", "batch leases require inherited POSIX file locks")
class BatchFixture(GoFixture):
    def setUp(self):
        super().setUp()
        self.repo = self.root / "repo"
        self.repo.mkdir()
        self.scripts = self.repo / "scripts"
        self.scripts.mkdir()
        for path in SCRIPT.parent.glob("verification_*.py"):
            shutil.copy2(path, self.scripts / path.name)
        shutil.copytree(SCRIPT.parent / "verification_lifecycle", self.scripts / "verification_lifecycle",
                        ignore=shutil.ignore_patterns("__pycache__"))
        shutil.copytree(SCRIPT.parent / "ci_policy", self.scripts / "ci_policy",
                        ignore=shutil.ignore_patterns("__pycache__"))
        for name in ["test-execution.py", "test-source-snapshot.sh", "test-run-isolation.sh", "test-run-lease.py",
                     "digest-run-lock.sh", "repo-snapshot-lock.sh", "snapshot-publish.sh",
                     "artifact-paths.sh", "artifact_paths.py", "checkout-cache-dir.sh", "sha256.sh",
                     "gitengine-fetch.sh", "analysis_tools.py"]:
            shutil.copy2(SCRIPT.with_name(name), self.scripts / name)
        live = json.loads(SCRIPT.with_name("verification-plan.json").read_text())
        self.catalog = {"resources": {}, "private": [], "capacity": {}, "provisions": {},
            "worktree_inputs": {}, "not_run": {"tags": {}, "tests": []}, "den_shell": [], "ready_drift": {},
            "passthrough_arguments": {}, "impact": live["impact"], "scheduling": live["scheduling"],
            "fuzz": {"tags": [], "smoke_seconds": 1, "targets": {"./good": {"FuzzFixture": 1}}},
            "ci": {"fixture": {"targets": ["test:digest"], "minutes": 30}},
            "environment": {"names": ["PATH", "HOME", "TMPDIR", "USER", "LANG"],
                            "prefixes": ["LC_", "GO", "PW_", "FIXTURE_", "XDG_"]},
            "selection": {"test:digest": "go", "den:harness:test": "playwright"},
            "groups": {"check-fast": ["build", "lint", "unit"]}, "go": {
            "test:digest": {"packages": ["./..."], "options": []}},
            "tasks": {name: [name] for name in ["build", "lint", "unit", "den:harness:test"]}}
        self.save_catalog()
        (self.repo / "source.txt").write_text("initial")
        (self.repo / "lycaon").mkdir()
        (self.repo / "lycaon" / "fixture.txt").write_text("fixture\n")
        for package in ("good", "bad", "shared"):
            (self.repo / "lycaon" / package).mkdir()
            (self.repo / "lycaon" / package / "fixture_test.go").write_text("package fixture\n")
        (self.repo / "lycaon-den" / "e2e").mkdir(parents=True)
        (self.repo / "lycaon-den" / "e2e" / "fixture.spec.ts").write_text("")
        (self.repo / ".gitignore").write_text(".task/\n.bin/\n")
        (self.repo / "Taskfile.yml").write_text("fixture")
        self.calls = self.root / "calls.jsonl"
        self.hold = self.root / "hold"
        self.release = self.root / "release"
        self.tools = self.root / "tools"
        self.tools.mkdir()
        fake = '''#!/usr/bin/env python3
import json, os, pathlib, subprocess, sys, time
args=sys.argv[1:]
if '--dry' in args:
 plan=json.loads((pathlib.Path.cwd()/'scripts/verification-plan.json').read_text())
 end=args.index('--') if '--' in args else len(args)
 for name in args[args.index('--force')+1:end] or ['default']:
  if name not in {*plan['groups'], *plan['go'], *plan['tasks'], *plan['resources'], 'default', 'test:forwards', 'test:drops', 'test:exclusive'}:
   print('task: Available tasks for this project:', file=sys.stderr)
   print('task: Task "%s" does not exist' % name, file=sys.stderr); sys.exit(200)
  forwarded=args[end+1:] if name in {*plan['selection'], 'test:forwards'} else []
  print('task: [%s] fixture %s' % (name, ' '.join(forwarded)), file=sys.stderr)
 sys.exit(0)
name=[a for a in (args[:args.index('--')] if '--' in args else args) if not a.startswith('-')][-1]
root=pathlib.Path.cwd()
subprocess.run([sys.executable,str(root/'scripts/test-execution.py'),'holding'],pass_fds=(200,),check=True)
record={'name':name, 'source':(root/'source.txt').read_text(), 'cwd':str(root), 'workers':os.environ['PW_TEST_WORKERS'], 'pid':os.getpid()}
record.update(cargo_target=os.environ.get('CARGO_TARGET_DIR'), compiler_cache=os.environ.get('PW_COMPILER_CACHE_DIR'))
record['git']={k:subprocess.run(['git','config','--get',k],capture_output=True,text=True).stdout.strip() for k in ('core.fsmonitor','gc.autoDetach','maintenance.autoDetach')}
with open(os.environ['FIXTURE_CALLS'],'a') as f: f.write(json.dumps(record)+'\\n')
if pathlib.Path(os.environ['FIXTURE_HOLD']).exists():
 while not pathlib.Path(os.environ['FIXTURE_RELEASE']).exists(): time.sleep(.01)
assert (root/'source.txt').is_file(), 'source lease was lost'
subprocess.run([sys.executable,str(root/'scripts/test-execution.py'),'holding'],check=True)
output=pathlib.Path(os.environ.get('FIXTURE_OUTPUT','missing'))/name.replace(':','_')
if output.is_file(): sys.stdout.buffer.write(output.read_bytes()); sys.stdout.flush()
print('fixture '+name, flush=True)
sys.exit(1 if name == os.environ.get('FIXTURE_FAIL') else 0)
'''
        (self.repo / "task").write_text(fake)
        (self.repo / "task").chmod(0o755)
        (self.tools / "go").write_text('''#!/usr/bin/env python3
import json, sys
if sys.argv[1] == 'env': print('/tmp/verification-fixture-gocache')
else:
 for arg in sys.argv[2:]:
  if arg.startswith('./'): print(json.dumps({'ImportPath':'fixture/'+arg[2:]}))
''')
        (self.tools / "go").chmod(0o755)
        (self.scripts / "go-test-digest.sh").write_text('''#!/usr/bin/env bash
exec python3 scripts/fake-digest.py "$@"
''')
        (self.scripts / "fake-digest.py").write_text('''import json, os, pathlib, sys, time
args=sys.argv[1:]; packages=[p for p in args[args.index('--')+1:] if not p.startswith('-')]
with open(os.environ['FIXTURE_CALLS'],'a') as f: f.write(json.dumps({'packages':packages})+'\\n')
events=os.environ.get('PW_TEST_STAGE_EVENTS')
if events and os.environ.get('FIXTURE_EARLY'):
 with open(events,'a') as f:
  for p in packages:
   if p.endswith('/bad'): f.write(json.dumps({'package':p,'exit_code':1,'tests':['TestBad']})+'\\n')
if pathlib.Path(os.environ['FIXTURE_HOLD']).exists():
 while not pathlib.Path(os.environ['FIXTURE_RELEASE']).exists(): time.sleep(.01)
results={p:('fail' if p.endswith('/bad') else 'pass') for p in packages}
if os.environ.get('FIXTURE_MISSING'): results.pop(packages[-1], None)
code=1 if 'fail' in results.values() else 0
pathlib.Path(os.environ['PW_TEST_STAGE_RESULT']).write_text(json.dumps({'completed':True,'packages':results,'process_exit_code':code,'digest_exit_code':code}))
sys.exit(code)
''')
        self.git("init", "-q")
        self.git("add", ".")
        self.git("-c", "user.name=Verification fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Fixture")
        # The executor's own subprocesses resolve the history under XDG_CACHE_HOME below.
        self.queue = execution.Queue(self.root / "queue", self.root / "user-cache/paintedwolf/verification")
        self.artifacts = self.root / "artifacts"
        self.artifacts.mkdir(parents=True, exist_ok=True)
        self.env = self.fixture_environment()
        env_patcher = unittest.mock.patch.dict(os.environ, {
            "PW_ARTIFACT_ROOT": str(self.artifacts),
            "PW_TEST_ARTIFACT_ROOT": str(self.artifacts),
            "PW_LOCK_ROOT": str(self.root / "locks"),
        })
        env_patcher.start()
        self.addCleanup(env_patcher.stop)
        self.processes = []
        self.collected = set()
        self.addCleanup(self.cleanup_processes)
        self.queue.pause("fixture")

    def fixture_environment(self, *, inherit_host=True):
        """Build the fixture process environment, optionally isolating from parent-repo host keys."""
        from verification_plan import SCHEDULER_ENV
        if inherit_host:
            base = {key: value for key, value in os.environ.items() if key not in SCHEDULER_ENV
                    and not key.startswith("PW_SOURCE_")
                    and key not in {"PW_TEST_ARTIFACT_ROOT", "PW_COMPILER_CACHE_DIR", "CARGO_TARGET_DIR"}}
        else:
            base = {key: os.environ[key] for key in ("HOME", "LANG", "LC_ALL", "TMPDIR", "USER") if key in os.environ}
        return {
            **base,
            **self.go_fixture_environment(),
            "PW_TEST_EXECUTION_ROOT": str(self.queue.root),
            "PW_TEST_WORKERS": "1",
            "PW_ARTIFACT_ROOT": str(self.artifacts),
            "PW_LOCK_ROOT": str(self.root / "locks"),
            "XDG_CACHE_HOME": str(self.root / "user-cache"),
            "PW_TEST_SNAPSHOT_ROOT": str(self.root / "snapshots"),
            "FIXTURE_CALLS": str(self.calls),
            "FIXTURE_HOLD": str(self.hold),
            "FIXTURE_RELEASE": str(self.release),
            "PATH": str(self.tools) + os.pathsep + os.environ["PATH"],
        }

    def git(self, *args):
        return subprocess.check_output(["git", "-C", str(self.repo), *args], text=True, stderr=subprocess.STDOUT)

    def save_catalog(self):
        """Targets whose test declares nothing hold the whole host."""
        stages = {"go:bundled" if recipe.get("bundled") else "go" for recipe in self.catalog["go"].values()}
        for name in {*stages, *self.catalog["tasks"], *self.catalog["scheduling"]["interactive"],
                     "test:exclusive", "test:forwards"}:
            self.catalog["resources"].setdefault(name, {"locks": ["*"], "workers": "all"})
        (self.scripts / "verification-plan.json").write_text(json.dumps(self.catalog))

    def start(self, *names, env=None):
        process = subprocess.Popen([sys.executable, str(self.scripts / "test-execution.py"), "task", "--",
                                    str(self.repo / "task"), str(self.repo), *names], cwd=self.repo,
                                   env=env or self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        self.processes.append(process)
        return process

    def run_queued(self, command, **kwargs):
        """Run a command that waits on the fixture's execution queue, failing immediately if the queue is paused."""
        if self.queue.status().get("paused"):
            self.fail("BatchFixture queue is paused; call self.queue.resume() before running a command that waits on the queue")
        return subprocess.run(command, **kwargs)

    def await_condition(self, predicate, producer=None):
        """Wait for queue state; a producer that exits before it holds fails the wait with its output."""
        await_state(self, predicate, processes=(producer,) if producer is not None else (),
                    describe=lambda: json.dumps(self.queue.status()), interval=.02)

    def queued(self, count):
        """Wait for `count` queued requests; the newest uncollected request is the one expected to queue."""
        newest = (self.processes[-1]
                  if self.processes and self.processes[-1] not in self.collected and _has_open_pipes(self.processes[-1])
                  else None)
        self.await_condition(lambda: len([e for e in self.queue.status()["runs"] if e.get("kind") == "request"]) == count,
                             newest)

    def collect(self, process, code=0):
        self.collected.add(process)
        out, err = process.communicate()
        self.assertEqual(process.returncode, code, out + err)
        return out + err

    def wait_result(self, job_id, code):
        """A failed wait follows its stdout JSON with a digest on stderr."""
        process = self.start("--wait", job_id)
        out, err = process.communicate()
        self.assertEqual(process.returncode, code, out + err)
        return json.loads(out)

    def records(self):
        return [json.loads(line) for line in self.calls.read_text().splitlines()] if self.calls.exists() else []

    def receipts(self):
        return [json.loads(path.read_text()) for path in (self.artifacts / "verification").glob('*/*.json')
                if '"request":' in path.read_text()]

    def cleanup_processes(self):
        self.release.touch()
        for process in self.processes:
            reap_process(process, timeout=15)
        while self.queue.status()["runs"]:
            time.sleep(.05)
