"""Run the Go fuzz targets the verification plan declares.

Every target is declared in the plan's fuzz section with the seconds of
exploration it is given. That time is what the fuzzer gets, never a limit
that fails a run: a target fails only when its seeds or committed corpus
fail, or exploration writes a crasher. A target the source
declares and the plan does not, or the reverse, fails the run before any
fuzzing, so the plan stays the one list of targets.

`run` explores the declared targets of the requested packages for their
declared time. `smoke` explores, for the plan's smoke seconds, every target in
a package the change touches directly.
"""

import argparse
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import signal
import stat
import subprocess
import sys
import tempfile

import change_report
from fuzz_plan.findings import MANIFEST_NAME, Finding, finding_rel_path
from verification_plan import FUZZ_TARGET, GO_MODULE, catalog

MODULE = GO_MODULE.name
SOURCE_TARGET = re.compile(r"^func (Fuzz\w*)\(", re.M)


class _Interrupted(BaseException):
    def __init__(self, signum):
        super().__init__(f"interrupted by signal {signum}")
        self.signum = signum


class _SignalGuard:
    """Defers SIGINT/SIGTERM during atomic snapshot publish and tracks interruption."""

    def __init__(self):
        self.signum = None
        self._defer = False
        self._previous = {}

    def install(self):
        for sig in (signal.SIGINT, signal.SIGTERM):
            try:
                self._previous[sig] = signal.getsignal(sig)
                signal.signal(sig, self._handle)
            except ValueError:
                pass
        return self

    def restore(self):
        for sig, prev in self._previous.items():
            try:
                signal.signal(sig, prev)
            except ValueError:
                pass
        self._previous.clear()

    def _handle(self, signum, _frame):
        if self.signum is None:
            self.signum = signum
        if not self._defer:
            raise _Interrupted(signum)

    def begin_commit(self):
        self._defer = True

    def end_commit(self):
        self._defer = False
        if self.signum is not None:
            raise _Interrupted(self.signum)


class _SnapshotPublisher:
    """Publishes complete, coherent fuzz-findings snapshots without extra-file gaps.

    Initial publication into an absent destination is a single rename from a
    private sibling staging directory. Subsequent updates replace only a
    directory created by this run using a signal-deferred two-rename swap into
    a private mkdtemp parking container, preserving the prior snapshot if
    promotion or recovery fails.
    """

    def __init__(self, target_dir, guard):
        self.target_dir = Path(target_dir)
        self.guard = guard
        self._entries = []  # [(rel_path, data_bytes, entry_dict)]
        self._published_identity = None  # (st_dev, st_ino) of snapshot published by this run
        self._published_files = {}  # {rel_path: (st_dev, st_ino, st_size, sha256_hex)}
        self._published_dirs = []  # relative subdirs created by this run, deepest-first
        self.retained_parked_dirs = []  # parked snapshot dirs kept intact after mismatch

    def validate_destination(self):
        if not self.target_dir.exists():
            return
        if self.target_dir.is_symlink() or not self.target_dir.is_dir():
            raise ValueError(f"refusing to overwrite non-directory findings destination: {self.target_dir}")
        if any(self.target_dir.iterdir()):
            raise ValueError(f"refusing to overwrite non-empty findings directory: {self.target_dir}")

    def add_and_publish(self, rel_path, data_bytes, entry_dict):
        self._entries.append((rel_path, data_bytes, entry_dict))
        self._publish()

    @staticmethod
    def _parked_snapshot_matches(prev_dir, expected_files, expected_dirs):
        """Return True iff prev_dir contains only the exact unmodified files/dirs from this run."""
        expected_dir_set = set(expected_dirs)
        observed_dirs = set()
        observed_files = set()
        try:
            for root, dirs, files in os.walk(prev_dir, followlinks=False):
                root_path = Path(root)
                rel_root = root_path.relative_to(prev_dir)
                if rel_root != Path("."):
                    rel_dir = rel_root.as_posix()
                    if rel_dir not in expected_dir_set:
                        return False
                    observed_dirs.add(rel_dir)
                for dirname in dirs:
                    if os.path.islink(root_path / dirname):
                        return False
                for filename in files:
                    candidate = root_path / filename
                    st = os.lstat(candidate)
                    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
                        return False
                    rel_path = candidate.relative_to(prev_dir).as_posix()
                    if rel_path not in expected_files:
                        return False
                    observed_files.add(rel_path)
                    exp_dev, exp_ino, exp_size, exp_sha256 = expected_files[rel_path]
                    if (st.st_dev, st.st_ino, st.st_size) != (exp_dev, exp_ino, exp_size):
                        return False
                    if hashlib.sha256(candidate.read_bytes()).hexdigest() != exp_sha256:
                        return False
        except OSError:
            return False
        return observed_files == set(expected_files) and observed_dirs == expected_dir_set

    @classmethod
    def _cleanup_parked_snapshot(cls, prev_dir, park_parent, expected_files, expected_dirs):
        """Remove a parked snapshot only when every entry matches this run's published digests.

        If any file was modified (including an equal-length in-place rewrite) or any
        foreign entry is present, skip cleanup of the entire parked snapshot and return False.
        """
        if not cls._parked_snapshot_matches(prev_dir, expected_files, expected_dirs):
            return False
        for rel_path in expected_files:
            try:
                os.unlink(prev_dir / rel_path)
            except OSError:
                return False
        for rel_dir in expected_dirs:
            try:
                os.rmdir(prev_dir / rel_dir)
            except OSError:
                return False
        try:
            os.rmdir(prev_dir)
        except OSError:
            return False
        if park_parent is not None:
            try:
                os.rmdir(park_parent)
            except OSError:
                pass
        return True

    def _publish(self):
        parent = self.target_dir.parent
        parent.mkdir(parents=True, exist_ok=True)
        stage_dir = Path(tempfile.mkdtemp(prefix=f".{self.target_dir.name}.stage-", dir=parent))
        park_parent = None
        prev_dir = None
        moved_prev = False
        moved_stage = False
        superseded = False
        prior_files = dict(self._published_files)
        prior_dirs = list(self._published_dirs)
        try:
            staged_files = {}
            staged_dir_set = set()
            for rel_path, data_bytes, _ in self._entries:
                dest = stage_dir / rel_path
                dest.parent.mkdir(parents=True, exist_ok=True)
                dest.write_bytes(data_bytes)
                st = os.lstat(dest)
                staged_files[rel_path] = (
                    st.st_dev, st.st_ino, st.st_size, hashlib.sha256(data_bytes).hexdigest(),
                )
                rel_parent = PurePosixPath(rel_path).parent
                while rel_parent != PurePosixPath("."):
                    staged_dir_set.add(rel_parent.as_posix())
                    rel_parent = rel_parent.parent
            manifest_records = [entry for _, _, entry in self._entries]
            manifest_bytes = (json.dumps(manifest_records, indent=2, sort_keys=True) + "\n").encode("utf-8")
            manifest_path = stage_dir / MANIFEST_NAME
            manifest_path.write_bytes(manifest_bytes)
            m_stat = os.lstat(manifest_path)
            staged_files[MANIFEST_NAME] = (
                m_stat.st_dev, m_stat.st_ino, m_stat.st_size, hashlib.sha256(manifest_bytes).hexdigest(),
            )
            staged_dirs = sorted(staged_dir_set, key=lambda p: p.count("/"), reverse=True)
            stage_stat = os.lstat(stage_dir)
            stage_identity = (stage_stat.st_dev, stage_stat.st_ino)
            self.guard.begin_commit()
            try:
                if self.target_dir.exists() or self.target_dir.is_symlink():
                    if self._published_identity is None:
                        # Destination was absent or empty at validation; rmdir refuses
                        # any directory populated by another writer since then.
                        try:
                            os.rmdir(self.target_dir)
                        except OSError as error:
                            raise ValueError(
                                f"refusing to overwrite destination populated after validation: {self.target_dir}"
                            ) from error
                    else:
                        cur_stat = os.lstat(self.target_dir)
                        if (cur_stat.st_dev, cur_stat.st_ino) != self._published_identity:
                            raise ValueError(
                                f"refusing to overwrite destination replaced by another writer: {self.target_dir}"
                            )
                        park_parent = Path(tempfile.mkdtemp(prefix=f".{self.target_dir.name}.prev-", dir=parent))
                        prev_dir = park_parent / "snapshot"
                        os.rename(self.target_dir, prev_dir)
                        moved_prev = True
                        parked_stat = os.lstat(prev_dir)
                        if (parked_stat.st_dev, parked_stat.st_ino) != self._published_identity:
                            raise ValueError(
                                f"refusing to replace snapshot switched before parking: {self.target_dir}"
                            )
                os.rename(stage_dir, self.target_dir)
                moved_stage = True
                self._published_identity = stage_identity
                self._published_files = staged_files
                self._published_dirs = staged_dirs
                superseded = moved_prev
            except BaseException:
                if moved_prev and not moved_stage and prev_dir is not None:
                    try:
                        os.rename(prev_dir, self.target_dir)
                        moved_prev = False
                    except OSError:
                        # Keep prev_dir intact as the only remaining good snapshot.
                        pass
                raise
            finally:
                if superseded and prev_dir is not None:
                    if not self._cleanup_parked_snapshot(prev_dir, park_parent, prior_files, prior_dirs):
                        self.retained_parked_dirs.append(prev_dir)
                        print(
                            f"fuzz: retained parked snapshot with unexpected contents: {prev_dir}",
                            file=sys.stderr,
                        )
                elif not moved_prev and park_parent is not None:
                    try:
                        os.rmdir(park_parent)
                    except OSError:
                        pass
                self.guard.end_commit()
        finally:
            if not moved_stage and stage_dir.exists():
                shutil.rmtree(stage_dir, ignore_errors=True)


def declaration(plan=None):
    """The plan's fuzz section: listing tags, smoke seconds and seconds per target."""
    return (plan or catalog())["fuzz"]


def go(*args, capture=True):
    kwargs = {"cwd": GO_MODULE, "text": True}
    if capture:
        kwargs["stdout"] = subprocess.PIPE
        kwargs["stderr"] = subprocess.PIPE
    proc = subprocess.Popen(["go", *args], **kwargs)
    try:
        stdout, stderr = proc.communicate()
    except BaseException:
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
        raise
    return subprocess.CompletedProcess(["go", *args], proc.returncode, stdout=stdout, stderr=stderr)


def test_files(tags, patterns):
    """{import path: (./relative directory, test files the tags select)} for packages under patterns."""
    result = go("list", "-e", f"-tags={','.join(tags)}", "-f",
                "{{.ImportPath}}\t{{.Dir}}\t{{join .TestGoFiles \" \"}} {{join .XTestGoFiles \" \"}}", *patterns)
    if result.returncode:
        raise RuntimeError(f"go list: {result.stderr.strip()}")
    packages, module = {}, GO_MODULE.resolve()
    for line in result.stdout.splitlines():
        path, directory, files = line.split("\t")
        packages[path] = ("./" + Path(directory).relative_to(module).as_posix(),
                          [Path(directory, name) for name in files.split()])
    return packages


def listed(tags, patterns):
    """{package: [targets]} for packages under patterns, by go test -list over those with a Fuzz function."""
    candidates = {path: package for path, (package, files) in test_files(tags, patterns).items()
                  if any(SOURCE_TARGET.search(file.read_text(errors="replace")) for file in files)}
    if not candidates:
        return {}
    result = go("test", f"-tags={','.join(tags)}", "-list=^Fuzz", *sorted(candidates.values()))
    if result.returncode:
        raise RuntimeError(f"go test -list: {result.stdout}{result.stderr}".strip())
    targets, pending = {}, []
    for line in result.stdout.splitlines():
        fields = line.split()
        if FUZZ_TARGET.fullmatch(line):
            pending.append(line)
        elif len(fields) > 1 and fields[0] == "ok" and fields[1] in candidates:
            if pending:
                targets[candidates[fields[1]]] = pending
            pending = []
    return targets


def mismatches(found, declared, complete):
    """Targets the source and the plan disagree on. An incomplete listing cannot see stale declarations."""
    problems = [f"{package} {target} is not declared in the plan's fuzz section"
                for package, targets in sorted(found.items()) for target in targets
                if target not in declared.get(package, {})]
    if complete:
        problems += [f"{package} {target} is declared but no test file defines it"
                     for package, targets in sorted(declared.items()) for target in sorted(targets)
                     if target not in found.get(package, [])]
    return problems


def touched_packages(paths):
    """./relative package directories holding a changed file, or a changed file under their testdata."""
    packages = set()
    for path in paths:
        parts = PurePosixPath(path).parts
        if len(parts) < 2 or parts[0] != MODULE:
            continue
        directory = parts[1:-1]
        if "testdata" in directory:
            directory = directory[:directory.index("testdata")]
        if directory and (GO_MODULE.joinpath(*directory)).is_dir():
            packages.add("./" + "/".join(directory))
    return sorted(packages)


def schedule(mode, packages, plan=None):
    """(package, target, seconds) to explore, after checking the plan against the source."""
    fuzz = declaration(plan)
    if mode == "smoke":
        scope = change_report.resolve(GO_MODULE.parent)
        print(f"fuzz smoke: {scope.describe() if scope else 'no change base'}", file=sys.stderr)
        packages = touched_packages(scope.paths) if scope else []
        if not packages:
            return []
    found = listed(fuzz["tags"], packages or ["./..."])
    problems = mismatches(found, fuzz["targets"], complete=mode == "run" and not packages)
    if problems:
        raise ValueError("\n".join(problems))
    return [(package, target, fuzz["smoke_seconds"] if mode == "smoke" else fuzz["targets"][package][target])
            for package, targets in sorted(found.items()) for target in targets]


def _record_crashers(package, target, new_files, failure_output, flags, findings_dir, source_sha, run_id, records,
                     publisher=None):
    """Replay each newly written crasher once and publish a coherent snapshot if findings_dir is set."""
    for crasher in sorted(new_files):
        if not crasher.is_file():
            continue
        finding_id = crasher.name
        replay = go("test", *flags, f"-run=^{target}$/{finding_id}", package, capture=True)
        entry = Finding(
            package=package, target=target, id=finding_id, commit=source_sha, run_id=run_id,
            failure_output=failure_output, reproduced=replay.returncode != 0,
        )
        entry_dict = entry._asdict()
        records.append(entry_dict)
        if publisher is not None:
            publisher.add_and_publish(finding_rel_path(package, target, finding_id), crasher.read_bytes(), entry_dict)
        elif findings_dir:
            dest = Path(findings_dir) / finding_rel_path(package, target, finding_id)
            dest.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(crasher, dest)


def explore(package, target, seconds, tags, workers, *, findings_dir="", source_sha="", run_id="", records=None,
            publisher=None):
    """1 when the seeds or committed corpus fail, or exploration writes a crasher; otherwise 0."""
    flags = [f"-tags={','.join(tags)}", "-timeout=0", f"-p={workers}", f"-parallel={workers}"]
    replay = go("test", *flags, f"-run=^{target}$", package, capture=False).returncode
    if replay:
        return replay
    # go test also fails when -fuzztime runs out before exploring, as during
    # baseline coverage on a slow runner; a crasher is the file Go writes for it.
    crashers = GO_MODULE / package / "testdata" / "fuzz" / target
    before = set(crashers.iterdir()) if crashers.is_dir() else set()
    proc = go("test", *flags, "-run=^$", f"-fuzz=^{target}$", f"-fuzztime={seconds}s", package, capture=True)
    if proc.stdout:
        sys.stdout.write(proc.stdout)
        sys.stdout.flush()
    if proc.stderr:
        sys.stderr.write(proc.stderr)
        sys.stderr.flush()
    new_files = (set(crashers.iterdir()) - before) if crashers.is_dir() else set()
    if new_files:
        failure_output = (proc.stdout or "") + (proc.stderr or "")
        _record_crashers(package, target, new_files, failure_output, flags, findings_dir, source_sha, run_id,
                         records if records is not None else [], publisher=publisher)
        return 1
    if proc.returncode < 0:
        raise _Interrupted(-proc.returncode)
    return 0


def summary(results, *, total_planned=None, interrupted_target=None):
    rows = ["| Package | Target | Seconds | Result |", "|---|---|---|---|"]
    rows += [f"| `{package}` | `{target}` | {seconds} | {'passed' if code == 0 else 'failed'} |"
             for package, target, seconds, code in results]
    if interrupted_target is not None:
        package, target, seconds = interrupted_target
        rows.append(f"| `{package}` | `{target}` | {seconds} | interrupted |")
    if total_planned is not None and len(results) < total_planned:
        remaining = total_planned - len(results) - (1 if interrupted_target is not None else 0)
        if remaining > 0:
            rows.append(f"| _({remaining} remaining target(s))_ | — | — | not run |")
    return "\n".join(rows) + "\n"


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("mode", choices=["run", "smoke"])
    parser.add_argument("packages", nargs="*", help="./relative package patterns; run only")
    parser.add_argument("--findings-dir", default=os.environ.get("PW_FUZZ_FINDINGS_DIR", ""))
    args = parser.parse_args(argv)
    if args.mode == "smoke" and args.packages:
        parser.error("smoke selects the packages the change touches")
    packages = [] if args.packages == ["./..."] else args.packages
    try:
        planned = schedule(args.mode, packages)
    except (RuntimeError, ValueError) as error:
        print(f"fuzz: {error}", file=sys.stderr)
        return 1
    if not planned:
        print("fuzz: no declared target in scope", file=sys.stderr)
        return 0
    tags = declaration()["tags"]
    workers = os.environ["PW_FUZZ_WORKERS"]
    findings_dir = args.findings_dir if args.mode == "run" else ""
    source_sha = os.environ.get("PW_FUZZ_SOURCE_SHA", os.environ.get("GITHUB_SHA", ""))
    run_id = os.environ.get("GITHUB_RUN_ID", "")
    guard = _SignalGuard().install()
    publisher = _SnapshotPublisher(findings_dir, guard) if findings_dir else None
    if publisher is not None:
        try:
            publisher.validate_destination()
        except ValueError as error:
            guard.restore()
            print(f"fuzz: {error}", file=sys.stderr)
            return 1
    results, records = [], []
    interrupted_signum = None
    interrupted_target = None
    try:
        for package, target, seconds in planned:
            print(f"fuzz: {package} {target}: exploring {seconds}s with {workers} worker(s)", file=sys.stderr, flush=True)
            interrupted_target = (package, target, seconds)
            code = explore(package, target, seconds, tags, workers,
                           findings_dir=findings_dir, source_sha=source_sha, run_id=run_id, records=records,
                           publisher=publisher)
            results.append((package, target, seconds, code))
            interrupted_target = None
    except _Interrupted as interrupted:
        interrupted_signum = interrupted.signum
    except KeyboardInterrupt:
        interrupted_signum = signal.SIGINT
    finally:
        guard.restore()
        status = "interrupted" if interrupted_signum is not None else "complete"
        report = summary(results, total_planned=len(planned),
                         interrupted_target=interrupted_target if interrupted_signum is not None else None)
        print(
            f"fuzz: {status} ({len(results)}/{len(planned)} target(s) completed, "
            f"{sum(seconds for _, _, seconds, _ in results)}s declared)\n{report}",
            file=sys.stderr,
        )
        if os.environ.get("GITHUB_STEP_SUMMARY"):
            with Path(os.environ["GITHUB_STEP_SUMMARY"]).open("a") as output:
                output.write(f"### Fuzz {args.mode} ({status}: {len(results)}/{len(planned)} target(s))\n\n{report}\n")
    if interrupted_signum is not None:
        return 128 + int(interrupted_signum)
    return 1 if any(code for *_, code in results) else 0

