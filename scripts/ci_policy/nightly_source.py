"""The exact commit and tree one nightly or candidate run verifies."""
import os
import subprocess
import sys

from ci_policy.github import api
from ci_policy.qualification_source import (
    ROOT,
    commit,
    require_compatible_tooling,
    verified_tree,
    verify_controller_checkout,
)


def _select_common(environment, *, input_var, allow_pull_request):
    event = environment.get("GITHUB_EVENT_NAME", "workflow_dispatch")
    ref = environment.get("GITHUB_REF", "refs/heads/main")
    requested = environment.get(input_var, "")

    if event == "pull_request":
        if not allow_pull_request:
            raise ValueError("pull_request event is not supported for this workflow")
        source = commit(environment["GITHUB_SHA"])
        tree = subprocess.check_output(["git", "rev-parse", source + "^{tree}"], cwd=ROOT, text=True).strip()
        return {"sha": source, "tree": tree, "trusted_main": False}

    controller = commit(environment.get("GITHUB_WORKFLOW_SHA") or environment["GITHUB_SHA"])
    verify_controller_checkout(controller)

    if event == "schedule":
        if requested:
            raise ValueError("scheduled runs stay pinned to their event commit")
        source = commit(environment["GITHUB_SHA"])
    elif event == "workflow_dispatch":
        source = commit(requested or environment["GITHUB_SHA"])
    else:
        raise ValueError(f"unsupported event {event!r}")

    trusted_main = ref == "refs/heads/main"
    if trusted_main:
        repository = environment["GITHUB_REPOSITORY"]
        tip = api(f"repos/{repository}/git/ref/heads/main")["object"]["sha"]
        subprocess.run(["git", "fetch", "--no-tags", "origin", tip], cwd=ROOT, check=True)
        tree = verified_tree(source, controller, tip)
    else:
        # Non-main rehearsals run in an isolated ref cache namespace with no publishing capability.
        require_compatible_tooling(source, controller)
        tree = subprocess.check_output(["git", "rev-parse", source + "^{tree}"], cwd=ROOT, text=True).strip()
    return {"sha": source, "tree": tree, "trusted_main": trusted_main}


def select(environment):
    return _select_common(environment, input_var="NIGHTLY_SOURCE", allow_pull_request=False)


def select_candidate(environment):
    return _select_common(environment, input_var="CANDIDATE_SOURCE", allow_pull_request=True)


def main(argv=None):
    args = sys.argv[1:] if argv is None else list(argv)
    is_candidate = args == ["candidate"]
    title = "Candidate source" if is_candidate else "Nightly source"
    try:
        record = select_candidate(os.environ) if is_candidate else select(os.environ)
    except (ValueError, subprocess.CalledProcessError) as error:
        print(f"::error title={title}::{error}")
        return 1
    trusted_main = "true" if record.get("trusted_main") else "false"
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        output.write(f"sha={record['sha']}\ntree={record['tree']}\ntrusted-main={trusted_main}\n")
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as summary:
        summary.write(f"{title} `{record['sha']}`, tree `{record['tree']}`.\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
