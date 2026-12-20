"""Choose the width of a bounded stage before launching any of its children."""


def minimum(candidate):
    """A caller may have explicitly requested fewer workers than the profile floor."""
    return min(candidate.get("floor", candidate["workers"]), candidate["workers"])


def grant(candidate, records, capacity):
    """Return the demand to check. Below the floor, full demand keeps the stage waiting."""
    free = capacity - sum(entry["workers"] for entry in records if entry["state"] == "running")
    return min(free, candidate["workers"]) if free >= minimum(candidate) else candidate["workers"]


def limited_git(environment):
    """A Git child may be one of several build or test children in the same grant."""
    env = dict(environment)
    index = int(env.get("GIT_CONFIG_COUNT", 0))
    for key in ("checkout.workers", "pack.threads", "index.threads", "grep.threads"):
        env[f"GIT_CONFIG_KEY_{index}"] = key
        env[f"GIT_CONFIG_VALUE_{index}"] = "1"
        index += 1
    env["GIT_CONFIG_COUNT"] = str(index)
    return env
