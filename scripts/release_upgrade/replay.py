"""Admit diagnostic-only replay from retained release fixtures."""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import re
from ci_policy.github import api, pages, repository


def built_source_sha(fixtures: Path) -> str:
    """Return the built commit recorded in the prepared upgrade fixture plan."""
    plan = json.loads((fixtures / "plan.json").read_text())
    source_sha = plan.get("source_sha") if isinstance(plan, dict) else None
    if not isinstance(source_sha, str) or not re.fullmatch(r"[0-9a-f]{40}", source_sha):
        raise ValueError("upgrade fixture plan is missing a valid built source_sha")
    return source_sha


def summarize_built_commit(fixtures: Path, summary_path: str | Path) -> str:
    """Append the built commit from downloaded fixtures to the step summary."""
    source_sha = built_source_sha(fixtures)
    with open(summary_path, "a") as summary:
        summary.write(f"Built commit: `{source_sha}`\n")
    return source_sha


def select(run_id, release_tag):
    if release_tag:
        raise ValueError("diagnostic replay cannot request publication")
    if not re.fullmatch(r"[1-9][0-9]*", run_id):
        raise ValueError("rehearsal run must be a positive run ID")
    repo = repository()
    run = api(f"{repo}/actions/runs/{run_id}")
    if (run.get("path") != ".github/workflows/release.yml"
            or run.get("status") != "completed"
            or not (run.get("head_branch") == "main" or re.fullmatch(r"v[0-9][0-9A-Za-z.+-]*", run.get("head_branch", "")))
            or run.get("event") not in {"push", "workflow_dispatch"}
            or run.get("head_repository", {}).get("full_name") != os.environ["GITHUB_REPOSITORY"]):
        raise ValueError("fixtures require a completed release run in this repository")
    attempt = run["run_attempt"]
    jobs = list(pages(f"{repo}/actions/runs/{run_id}/attempts/{attempt}/jobs", "jobs"))
    if not any(job["name"] == "prepare-bundle-upgrade" and job["conclusion"] == "success" for job in jobs):
        raise ValueError("release run did not prepare authenticated upgrade fixtures")
    name = f"bundle-upgrade-fixtures-{attempt}"
    matches = [row for row in pages(f"{repo}/actions/runs/{run_id}/artifacts", "artifacts")
               if row["name"] == name and not row["expired"]]
    if len(matches) != 1:
        raise ValueError("release fixtures are absent, expired, or ambiguous")
    return {"run_id": int(run_id), "attempt": attempt, "run_head_sha": run["head_sha"],
            "artifact_id": matches[0]["id"], "artifact_digest": matches[0].get("digest")}


def main(argv: list[str] | None = None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--record-built-commit", type=Path, default=None,
                        help="Read plan.json from downloaded fixtures and append the built commit to GITHUB_STEP_SUMMARY")
    args = parser.parse_args(argv)
    if args.record_built_commit is not None:
        summarize_built_commit(args.record_built_commit, os.environ["GITHUB_STEP_SUMMARY"])
        return
    record = select(os.environ["REHEARSAL_RUN_ID"], os.environ.get("RELEASE_TAG", ""))
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        output.write(f"artifact_id={record['artifact_id']}\n")
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as summary:
        summary.write("Diagnostic only; publication is disabled.\n\n```json\n" + json.dumps(record, indent=2) + "\n```\n")


if __name__ == "__main__":
    main()
