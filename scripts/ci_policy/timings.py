"""Durations nightly measures: each lane records its own, the run publishes them merged in one
artifact, and every later hosted plan reads that file."""
import io
import json
import math
import os
from pathlib import Path
import subprocess
import sys
import zipfile

from ci_policy import github
from verification_results import GO_EXECUTED_ACTIONS

ARTIFACT = "nightly-timings"
FILE = "timings.json"
SPEC_FILES = "e2e-specs-*.json"
MAX_BYTES = 4 * 1024 * 1024
SLOWEST_TESTS = 50


def package_lanes():
    """Lanes that run the Go packages a change affects, so they measure each package."""
    from verification_plan import catalog
    return {name for name, lane in catalog()["ci"].items() if lane.get("phases") == "affected-packages"}


def race_lanes():
    """Nightly lanes that run the race recipe, so they measure each package under the race detector."""
    from verification_plan import catalog
    return {name for name, lane in catalog()["ci"].items()
            if "test:race" in lane["targets"] and "nightly" in lane["profiles"]}


def row_key(lane, shard):
    return f"{lane} {shard}" if shard else lane


def valid_seconds(value, *, allow_zero=False):
    return type(value) in (int, float) and math.isfinite(value) and (value >= 0 if allow_zero else value > 0)


def measured_packages(packages, durations):
    """Finite nonnegative numeric observations for selected packages; missing or invalid values are unmeasured."""
    observations = durations if isinstance(durations, dict) else {}
    return {package: observations[package] for package in packages
            if package in observations and valid_seconds(observations[package], allow_zero=True)}


def slowest(tests):
    """The longest tests first; ties order by name so the file is stable."""
    ranked = sorted(tests, key=lambda row: (-row["seconds"], row["package"], row["test"]))
    return ranked[:SLOWEST_TESTS]


def test_durations(root):
    """Every top-level Go test that finished in this job's stage streams."""
    tests = {}
    for stream in sorted((root / "verification").glob("*/stage-*-go.json")):
        with stream.open(errors="replace") as lines:
            for line in lines:
                try:
                    event = json.loads(line)
                except ValueError:
                    continue
                if not isinstance(event, dict):
                    continue
                name, package = event.get("Test"), event.get("Package")
                if (event.get("Action") in GO_EXECUTED_ACTIONS and isinstance(name, str) and "/" not in name
                        and isinstance(package, str) and valid_seconds(event.get("Elapsed"))):
                    key = (package, name)
                    tests[key] = max(tests.get(key, 0), event["Elapsed"])
    return [{"package": package, "test": name, "seconds": seconds} for (package, name), seconds in tests.items()]


def interval(row, start, finish):
    first, last = row.get(start), row.get(finish)
    if valid_seconds(first, allow_zero=True) and valid_seconds(last) and last >= first:
        return last - first
    return None


def stage_durations(root):
    for path in sorted((root / "verification").glob("*/stages.json")):
        for stage in json.loads(path.read_text()):
            elapsed = interval(stage, "started_at", "finished_at")
            if elapsed is not None:
                yield {"names": stage["names"], "seconds": round(elapsed, 3), "workers": stage["workers"]}


def vitest_durations(root):
    """Vitest reports milliseconds and absolute paths inside a disposable source snapshot."""
    path = root / "last-run" / "den-test.json"
    try:
        report = json.loads(path.read_text())
    except (OSError, ValueError):
        return {}
    files = {}
    rows = report.get("testResults") if isinstance(report, dict) else None
    for row in rows if isinstance(rows, list) else []:
        if not isinstance(row, dict) or not isinstance(row.get("name"), str):
            continue
        elapsed = interval(row, "startTime", "endTime")
        _, marker, relative = ("/" + row["name"]).rpartition("/lycaon-den/")
        if elapsed is not None and marker and relative and ".." not in Path(relative).parts:
            files["lycaon-den/" + relative] = round(elapsed / 1000, 3)
    return files


def package_timings(root, sharded):
    """Keep planner weights separate from per-binary costs, including repeated runs of a package."""
    packages, costs = {}, []
    for events in sorted((root / "verification").glob("*/stage-*-events.jsonl")):
        for line in events.read_text().splitlines():
            try:
                event = json.loads(line)
            except ValueError:
                continue
            if not isinstance(event, dict):
                continue
            name, elapsed = event.get("package"), event.get("elapsed")
            if not isinstance(name, str) or not valid_seconds(elapsed, allow_zero=True):
                continue
            if sharded:
                packages[name] = packages.get(name, 0) + elapsed
            if "cpu" in event:
                costs.append({"package": name, "seconds": elapsed, **event["cpu"],
                              "filesystems": event.get("filesystems", {})})
    return {name: round(seconds, 3) for name, seconds in sorted(packages.items())}, costs


def _read_weights(root):
    path = root / "ci" / "package-weights.json"
    try:
        data = json.loads(path.read_text())
    except (OSError, ValueError):
        return {}
    return data if isinstance(data, dict) else {}


def _planned_packages(stage):
    if not isinstance(stage, dict):
        return []
    planned = stage.get("planned_packages")
    if isinstance(planned, list):
        return list(dict.fromkeys(p for p in planned if isinstance(p, str) and p))
    command = stage.get("command")
    if isinstance(command, list) and "--" in command:
        tail = command[len(command) - command[::-1].index("--"):]
        selected = set(stage["packages"]) if isinstance(stage.get("packages"), list) else None
        tokens = [item for item in tail if isinstance(item, str) and item and not item.startswith("-")
                  and (selected is None or item in selected)]
        return list(dict.fromkeys(tokens))
    return []


def _stage_starts(path, stage):
    """Observed binary launch rank (1-based) and relative start offset per package, or None if stream is missing."""
    if not path.is_file():
        return None
    origin_mono = stage.get("started_monotonic") if isinstance(stage, dict) else None
    launches = {}
    rank = 0
    for line in path.read_text(errors="replace").splitlines():
        try:
            event = json.loads(line)
        except ValueError:
            continue
        if not isinstance(event, dict):
            continue
        package = event.get("package")
        if not isinstance(package, str) or not package or package in launches:
            continue
        rank += 1
        offset = None
        if valid_seconds(event.get("start_offset"), allow_zero=True):
            offset = round(float(event["start_offset"]), 3)
        elif (valid_seconds(event.get("started_monotonic"), allow_zero=True)
              and valid_seconds(origin_mono, allow_zero=True)
              and event["started_monotonic"] >= origin_mono):
            offset = round(float(event["started_monotonic"] - origin_mono), 3)
        launches[package] = {"observed_rank": rank, "start_offset": offset}
    return launches


def _stage_actuals(path):
    """Actual elapsed seconds per completed package from a stage's events stream."""
    if not path.is_file():
        return {}
    durations = {}
    for line in path.read_text(errors="replace").splitlines():
        try:
            event = json.loads(line)
        except ValueError:
            continue
        if not isinstance(event, dict):
            continue
        name, elapsed = event.get("package"), event.get("elapsed")
        if isinstance(name, str) and name and valid_seconds(elapsed, allow_zero=True):
            durations[name] = durations.get(name, 0.0) + float(elapsed)
    return {name: round(seconds, 3) for name, seconds in durations.items()}


def launch_summary(root):
    """Bounded package assignment, launch attribution, and largest actual package for this job."""
    weights = _read_weights(root)
    stage_rows = []
    seen_streams = set()
    for path in sorted((root / "verification").glob("*/stages.json")):
        batch = path.parent
        try:
            stages = json.loads(path.read_text())
        except (OSError, ValueError):
            continue
        if not isinstance(stages, list):
            continue
        for stage in stages:
            if not isinstance(stage, dict):
                continue
            has_go = isinstance(stage.get("packages"), list) or isinstance(stage.get("planned_packages"), list)
            planned = _planned_packages(stage)
            raw_selected = stage.get("packages")
            selected = (list(dict.fromkeys(p for p in raw_selected if isinstance(p, str) and p))
                        if isinstance(raw_selected, list) else list(planned))
            stage_id = stage.get("stage_id") if isinstance(stage.get("stage_id"), str) else ""
            starts_path = (batch / f"{stage_id}-events.starts") if stage_id else None
            events_path = (batch / f"{stage_id}-events.jsonl") if stage_id else None
            if not has_go and not planned and not (starts_path and starts_path.is_file()):
                continue
            if starts_path is not None:
                seen_streams.add(starts_path)
            stage_rows.append((stage, selected, planned, starts_path, events_path))
    for starts_path in sorted((root / "verification").glob("*/stage-*-events.starts")):
        if starts_path in seen_streams:
            continue
        stage_rows.append(({}, [], [], starts_path, starts_path.with_suffix(".jsonl")))
    if not stage_rows:
        return None
    selected_all = []
    launched_all = set()
    starts_complete = True
    largest = None
    for stage, selected, planned, starts_path, events_path in stage_rows:
        planned_ranks = {name: index for index, name in enumerate(planned, start=1)}
        launches = _stage_starts(starts_path, stage) if starts_path is not None else None
        actuals = _stage_actuals(events_path) if events_path is not None else {}
        if launches is None:
            starts_complete = False
        else:
            launched_all.update(launches)
        stage_selected = selected or (list(launches) if launches else list(actuals))
        selected_all.extend(stage_selected)
        for name, seconds in actuals.items():
            candidate_key = (-seconds, name)
            if largest is None or candidate_key < largest[0]:
                observed = launches.get(name) if launches is not None else None
                largest = (candidate_key, {
                    "package": name,
                    "seconds": seconds,
                    "measured": name in measured_packages([name], weights),
                    "planned_rank": planned_ranks.get(name),
                    "observed_rank": observed["observed_rank"] if observed is not None else None,
                    "start_offset": observed["start_offset"] if observed is not None else None,
                })
    unique_selected = list(dict.fromkeys(selected_all))
    known = measured_packages(unique_selected, weights)
    return {
        "selected": len(unique_selected),
        "measured": len(known),
        "unmeasured": len(unique_selected) - len(known),
        "launched": len(launched_all) if starts_complete else None,
        "largest": largest[1] if largest is not None else None,
    }


def record(root, run):
    """Write lane, stage, package and test durations beside the job's receipts."""
    packages, costs = package_timings(root, run["shard"])
    job_start = run.get('job_started_at')
    complete = valid_seconds(job_start, allow_zero=True) and job_start <= run['started_at']
    start = job_start if complete else run['started_at']
    measured = {"basis": "setup-and-execution" if complete else "execution", "lane": run["lane"], "shard": run["shard"], "status": run["status"],
                # A signal tears the job down part-way, so its time measures only where it stopped.
                "finished": type(run.get("exit_code")) is int and run["exit_code"] >= 0,
                "seconds": round(run["finished_at"] - start, 1),
                "packages": packages,
                "tests": slowest(test_durations(root))}
    if costs:
        measured["package_cpu"] = costs
    stages = list(stage_durations(root))
    if stages:
        measured["stages"] = stages
    if any("den:test" in stage["names"] for stage in stages):
        measured["vitest"] = vitest_durations(root)
    launch = launch_summary(root)
    if launch is not None:
        measured["launch"] = launch
    (root / "ci" / "timings.json").write_text(json.dumps(measured, indent=2) + "\n")


def spec_durations(report):
    """Seconds each Playwright spec file ran, retries included, from the JSON reporter's output."""
    def milliseconds(suite):
        own = sum(result["duration"] for spec in suite.get("specs", []) for test in spec.get("tests", [])
                  for result in test.get("results", []) if valid_seconds(result.get("duration"), allow_zero=True))
        return own + sum(milliseconds(child) for child in suite.get("suites", []))
    durations = {}
    for suite in report.get("suites", []):
        elapsed = milliseconds(suite)
        if isinstance(suite.get("file"), str) and elapsed > 0:
            durations[suite["file"]] = round(durations.get(suite["file"], 0) + elapsed / 1000, 3)
    return durations


def record_specs(report, output):
    """Write one browser shard's spec durations beside the job's receipts."""
    output = Path(output)
    output.parent.mkdir(parents=True, exist_ok=True)
    output.write_text(json.dumps(spec_durations(json.loads(Path(report).read_text())), indent=2, sort_keys=True) + "\n")


def merge_specs(paths):
    """Browser spec durations by file; a later attempt replaces the run it reran."""
    specs = {}
    for path in paths:
        measured = json.loads(path.read_text())
        if isinstance(measured, dict):
            specs.update({name: seconds for name, seconds in measured.items() if valid_seconds(seconds)})
    return specs


def merge(paths):
    """Durations of lanes that finished, whatever their verdict, by matrix row; every package duration the
    uninstrumented lane measured; and the slowest tests across lanes."""
    lanes, packages, race, tests = {}, {}, {}, {}
    for path in paths:
        measured = json.loads(path.read_text())
        if (measured.get("basis") == "setup-and-execution" and measured.get("finished") is True
                and valid_seconds(measured["seconds"])):
            lanes[row_key(measured["lane"], measured["shard"])] = measured["seconds"]
        for lanes_of, durations in ((package_lanes(), packages), (race_lanes(), race)):
            if measured.get("lane") in lanes_of:
                durations.update({name: seconds for name, seconds in measured["packages"].items()
                                  if valid_seconds(seconds, allow_zero=True)})
        for row in measured.get("tests", []):
            if valid_seconds(row.get("seconds")) and isinstance(row.get("package"), str) and isinstance(row.get("test"), str):
                key = (row["package"], row["test"])
                tests[key] = max(tests.get(key, 0), row["seconds"])
    return {"lanes": lanes, "packages": packages, "race_packages": race,
            "tests": slowest([{"package": package, "test": name, "seconds": seconds}
                              for (package, name), seconds in tests.items()])}


def publish(receipts, output, environment):
    """One file for the whole run, bound to the source it measured."""
    # One directory per receipt; the archive may root it at `ci/`. A later attempt sorts after the one it reran.
    measured = merge(sorted(Path(receipts).glob("*/**/timings.json")))
    measured["specs"] = merge_specs(sorted(Path(receipts).glob(f"*/**/{SPEC_FILES}")))
    measured.update(run=int(environment["GITHUB_RUN_ID"]),
                    source_sha=environment["SOURCE_SHA"], source_tree=environment["SOURCE_TREE"])
    Path(output).write_text(json.dumps(measured, indent=2, sort_keys=True) + "\n")
    return measured


def decode(raw):
    if len(raw) > MAX_BYTES:
        raise ValueError("timings archive exceeds its limit")
    with zipfile.ZipFile(io.BytesIO(raw)) as archive:
        members = archive.infolist()
        if len(members) != 1 or members[0].filename != FILE or members[0].file_size > MAX_BYTES:
            raise ValueError("timings archive has unexpected contents")
        measured = json.loads(archive.read(members[0]))
    if not isinstance(measured, dict) or not isinstance(measured.get("lanes"), dict) \
            or not isinstance(measured.get("packages"), dict):
        raise ValueError("timings file has no lane and package durations")
    return measured


def latest(repository):
    """The newest unexpired timings file a main nightly published; one listing and one download."""
    listing = github.api(f"repos/{repository}/actions/artifacts?name={ARTIFACT}&per_page=100")
    published = [artifact for artifact in listing["artifacts"]
                 if not artifact["expired"] and artifact["workflow_run"]["head_branch"] == "main"]
    if not published:
        print(f"No main nightly has published {ARTIFACT}", file=sys.stderr)
        return {}
    artifact = max(published, key=lambda row: row["created_at"])
    print(f"Downloading {ARTIFACT} artifact {artifact['id']} from nightly run {artifact['workflow_run']['id']}",
          file=sys.stderr)
    return decode(subprocess.check_output(["gh", "api", f"repos/{repository}/actions/artifacts/{artifact['id']}/zip"]))


def resolve(repository):
    """Measured timings, or none: a plan without them falls back to lane budgets and even shards."""
    try:
        return latest(repository)
    except (subprocess.CalledProcessError, OSError, KeyError, TypeError, ValueError, zipfile.BadZipFile) as error:
        detail = error.stderr.strip() if isinstance(error, subprocess.CalledProcessError) and isinstance(error.stderr, str) else error
        print(f"::warning title=Measured timings unavailable::{detail}".replace("\n", "%0A"), file=sys.stderr)
        return {}


def main(arguments):
    if arguments[0] == "specs":
        record_specs(*arguments[1:])
        return 0
    receipts, output = arguments
    measured = publish(receipts, output, os.environ)
    print(f"Merged {len(measured['lanes'])} lane, {len(measured['packages'])} package, "
          f"{len(measured['tests'])} test and {len(measured['specs'])} browser spec durations from {measured['source_sha']}")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
