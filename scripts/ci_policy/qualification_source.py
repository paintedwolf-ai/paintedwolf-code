"""Bind an immutable release candidate to its trusted dispatch controller."""
import json
import os
from pathlib import Path
import re
import subprocess
import sys

from ci_policy.github import api
from ci_policy.qualification_receipt import QualificationIdentity
from verification_plan import catalog

ROOT = Path(__file__).resolve().parents[2]


def commit(value):
    if not isinstance(value, str) or not re.fullmatch(r"[0-9a-f]{40}", value):
        raise ValueError("qualification source must be a full commit SHA")
    return subprocess.check_output(["git", "rev-parse", "--verify", value + "^{commit}"], cwd=ROOT, text=True).strip()


def require_compatible_tooling(source, controller):
    """Reusable workflow interfaces and checked-out execution tooling, as the plan declares them, must agree."""
    if source == controller:
        return
    paths = catalog()["impact"]["controller"]
    result = subprocess.run(["git", "diff", "--quiet", source, controller, "--", *paths], cwd=ROOT)
    if result.returncode == 1:
        raise ValueError("qualification source has different CI tooling; select a main commit with the "
                         f"controller's {', '.join(paths)}")
    result.check_returncode()


def verify_controller_checkout(controller):
    head = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip()
    if head != controller:
        raise ValueError("qualification controller checkout does not match its workflow revision")
    return head


def require_main_ancestor(source, tip):
    ancestor = subprocess.run(["git", "merge-base", "--is-ancestor", source, tip], cwd=ROOT)
    if ancestor.returncode:
        raise ValueError("qualification source is not an ancestor of current main")


def verified_tree(source, controller, tip, *, check_tooling=True):
    require_main_ancestor(source, tip)
    if check_tooling:
        require_compatible_tooling(source, controller)
    return subprocess.check_output(["git", "rev-parse", source + "^{tree}"], cwd=ROOT, text=True).strip()


def checkout_bound_source(environment):
    from ci_policy.qualification_receipt import require_binding
    record = json.loads(environment["QUALIFICATION_RECORD"])
    require_binding(record, environment)
    source = record["source_sha"]
    tree = verified_tree(source, record["controller_sha"], "refs/remotes/origin/main")
    if tree != record["source_tree"]:
        raise ValueError("qualification source tree differs from the bound record")
    subprocess.run(["git", "checkout", "--detach", source], cwd=ROOT, check=True)


def checkout_source(environment, argv=()):
    allow_tooling_drift = False
    controller_head = False
    target = None
    index = 0
    while index < len(argv):
        flag = argv[index]
        if flag == "--allow-tooling-drift":
            allow_tooling_drift = True
            index += 1
        elif flag == "--controller-head":
            controller_head = True
            index += 1
        elif flag == "--target" and index + 1 < len(argv):
            target = argv[index + 1]
            index += 2
        else:
            raise ValueError(f"unknown checkout-source argument: {flag}")

    source = commit(environment.get("SOURCE_SHA"))
    if controller_head:
        controller = commit(subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip())
    else:
        controller = commit(environment.get("GITHUB_WORKFLOW_SHA"))
        verify_controller_checkout(controller)

    event = environment.get("GITHUB_EVENT_NAME", "")
    ref = environment.get("GITHUB_REF", "")
    if event == "pull_request":
        if source != commit(environment.get("GITHUB_SHA")):
            raise ValueError("pull request source must match the event commit")
        tree = subprocess.check_output(["git", "rev-parse", source + "^{tree}"], cwd=ROOT, text=True).strip()
    elif ref == "refs/heads/main":
        tree = verified_tree(source, controller, "refs/remotes/origin/main", check_tooling=not allow_tooling_drift)
    else:
        if not allow_tooling_drift:
            require_compatible_tooling(source, controller)
        tree = subprocess.check_output(["git", "rev-parse", source + "^{tree}"], cwd=ROOT, text=True).strip()

    expected_tree = environment.get("SOURCE_TREE", "")
    if not re.fullmatch(r"[0-9a-f]{40}", expected_tree) or tree != expected_tree:
        raise ValueError("source tree differs from the bound record")

    if target:
        subprocess.run(["git", "worktree", "add", "--detach", target, source], cwd=ROOT, check=True)
    else:
        subprocess.run(["git", "checkout", "--detach", source], cwd=ROOT, check=True)
    return 0


def select_release_controller(environment):
    """Bind one immutable main controller SHA before classify switches to candidate source.

    Signed/notarized dry runs and publications in release.yml are restricted to admitted main;
    non-main rehearsals must use the isolated rehearsal workflows with disposable keys.
    """
    source = commit(environment.get("SOURCE_SHA"))
    publish = environment.get("PUBLISH") == "true"
    event = environment.get("GITHUB_EVENT_NAME", "")
    ref = environment.get("GITHUB_REF", "")
    if not publish and (event != "workflow_dispatch" or ref != "refs/heads/main"):
        raise ValueError("signed release dry runs must use admitted main; use release-rehearsal for non-main branches")
    controller = commit(subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip())
    require_main_ancestor(source, controller)
    tree = subprocess.check_output(["git", "rev-parse", source + "^{tree}"], cwd=ROOT, text=True).strip()
    return {
        "controller_sha": controller,
        "source_sha": source,
        "source_tree": tree,
        "publish": publish,
    }


def write_release_controller(environment):
    record = select_release_controller(environment)
    with open(environment["GITHUB_OUTPUT"], "a") as output:
        output.write(
            f"controller_sha={record['controller_sha']}\n"
            f"source_sha={record['source_sha']}\n"
            f"source_tree={record['source_tree']}\n"
            f"publish={'true' if record['publish'] else 'false'}\n"
        )
    return 0


def checkout_controller(environment, argv=()):
    """Verify an immutable controller commit is an ancestor of checked-out main, then detach to it."""
    target = None
    if len(argv) == 2 and argv[0] == "--target":
        target = argv[1]
    elif argv:
        raise ValueError(f"unknown checkout-controller argument: {argv[0]}")
    controller = commit(environment.get("CONTROLLER_SHA"))
    main_head = commit(subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip())
    require_main_ancestor(controller, main_head)
    if target:
        subprocess.run(["git", "worktree", "add", "--detach", target, controller], cwd=ROOT, check=True)
    else:
        subprocess.run(["git", "checkout", "--detach", controller], cwd=ROOT, check=True)
    return 0


def select_probe_controller(environment):
    """Bind release-secrets-check to immutable main controller tooling for both workflow_call and dispatch."""
    event = environment.get("GITHUB_EVENT_NAME", "")
    ref = environment.get("GITHUB_REF", "")
    called_controller = environment.get("CONTROLLER_SHA", "")
    called_source = environment.get("SOURCE_SHA", "")
    main_head = commit(subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip())
    if called_controller or called_source:
        controller = commit(called_controller)
        require_main_ancestor(controller, main_head)
        source = commit(called_source)
        require_main_ancestor(source, controller)
    else:
        if event != "workflow_dispatch" or ref != "refs/heads/main":
            raise ValueError("standalone release probe dispatch must run on refs/heads/main")
        controller = commit(environment.get("GITHUB_WORKFLOW_SHA"))
        require_main_ancestor(controller, main_head)
        source = commit(environment.get("GITHUB_SHA"))
        require_main_ancestor(source, controller)
    return {"controller_sha": controller, "source_sha": source}


def write_probe_controller(environment):
    record = select_probe_controller(environment)
    with open(environment["GITHUB_OUTPUT"], "a") as output:
        output.write(f"controller_sha={record['controller_sha']}\nsource_sha={record['source_sha']}\n")
    return 0


def select(environment):
    repository = environment["GITHUB_REPOSITORY"]
    event = environment["GITHUB_EVENT_NAME"]
    if environment["GITHUB_REF"] != "refs/heads/main" or event != "workflow_dispatch":
        raise ValueError("qualification requests must use the trusted main workflow")
    controller = commit(environment["GITHUB_WORKFLOW_SHA"])
    verify_controller_checkout(controller)
    source = commit(environment.get("QUALIFICATION_SOURCE") or environment["GITHUB_SHA"])
    tip = api(f"repos/{repository}/git/ref/heads/main")["object"]["sha"]
    subprocess.run(["git", "fetch", "--no-tags", "origin", tip], cwd=ROOT, check=True)
    tree = verified_tree(source, controller, tip)
    run_id = int(environment["GITHUB_RUN_ID"])
    return QualificationIdentity(version=1, repository=repository, run_id=run_id,
            run_attempt=int(environment["GITHUB_RUN_ATTEMPT"]), event=event,
            source_sha=source, source_tree=tree, controller_sha=controller)


def main():
    record = select(os.environ)
    encoded = json.dumps(record, separators=(",", ":"))
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        output.write(f"source-sha={record['source_sha']}\nrecord={encoded}\n")
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as summary:
        summary.write("### Qualification source\n\n```json\n" + json.dumps(record, indent=2) + "\n```\n")
    return 0


def cli(argv=None):
    args = sys.argv[1:] if argv is None else list(argv)
    if args == ["checkout"]:
        return checkout_bound_source(os.environ)
    if args[:1] == ["checkout-source"]:
        return checkout_source(os.environ, args[1:])
    if args[:1] == ["checkout-controller"]:
        return checkout_controller(os.environ, args[1:])
    if args == ["release-controller"]:
        return write_release_controller(os.environ)
    if args == ["probe-controller"]:
        return write_probe_controller(os.environ)
    return main()


if __name__ == "__main__":
    sys.exit(cli())
