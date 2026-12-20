"""Estimate admission phases independently so completed work is never charged twice."""

from verification_history import durations_path, estimate, scoped_estimate
from verification_plan import GO_MODULE, identity, module_path, stage_key, unscoped
from verification_resources import bounded_environment, go_stage_environment
from verification_state import read_state


CAPTURE = "Source capture"


def list_arguments(stage):
    flags = []
    options = stage["options"]
    for index, option in enumerate(options):
        if option == "--tags":
            flags.append("-tags=" + options[index + 1])
        elif option == "--race":
            flags.append("-race")
    flags.extend(flag for flag in stage["flags"] if flag.partition("=")[0] in {"-tags", "-race"})
    return ["go", "list", "-json", *flags, *stage["packages"]]


def discovery_name(command):
    # Only the history key treats equivalent pattern sets alike. Keep the
    # command intact, including build flag order and duplicate arguments.
    flags = [arg for arg in command[3:] if arg.startswith("-")]
    patterns = sorted({arg for arg in command[3:] if not arg.startswith("-")})
    return "Go package discovery " + identity([*command[:3], *flags, *patterns])


def forecast(queue, stage, workers, history, packages=None, environment=None):
    """Before capture, only literal package lists identify the exact selection."""
    if stage["kind"] != "go" or unscoped(stage):
        return estimate(history, stage["name"])
    request = packages is None
    if request:
        if any("..." in name for name in stage["packages"]) or not (GO_MODULE / "go.mod").is_file():
            return None
        prefix = module_path()
        packages = [prefix + name[1:] if name.startswith("./") else name for name in stage["packages"]]
    record = read_state(durations_path(queue)).get(stage_key(stage))
    if not isinstance(record, dict) or not packages:
        return None
    race = "--race" in stage["options"] or any(flag.partition("=")[0] == "-race" for flag in stage["flags"])
    env = go_stage_environment(environment or {}, workers, packages, race)
    slots = int(bounded_environment(env, workers)["GO_TEST_P"])
    for flag in stage["flags"]:
        if flag.startswith("-p="):
            slots = min(slots, int(flag[3:]))
    seconds = scoped_estimate(record, packages, slots)
    if not request:
        return seconds
    phases = [estimate(history, CAPTURE), estimate(history, discovery_name(list_arguments(stage))), seconds]
    return sum(phases) if None not in phases else None


def shared_stage(peers):
    """A merged selection with any scoped work requires timings for the whole union."""
    first = peers[0][1]
    if first["kind"] == "go":
        return next((stage for _, stage, _, _ in peers if not unscoped(stage)), first)
    return first
