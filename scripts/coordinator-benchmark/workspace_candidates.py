"""Stage complete config roots for the installed harness, without touching the checkout.

Each cell gets a fresh directory. Pass the returned config_root to the
existing sidecar and choose its standing lesson with PW_DATABASE_TRIAL.
No engine startup, provider transport or scoring lives here.
"""
from argparse import ArgumentParser
from hashlib import sha256
import json
from pathlib import Path
import shutil

MODULE = Path(__file__).resolve().parents[2] / "lycaon"
BASE = MODULE / "config"
PLATFORM = Path("packs/painted-wolf/platform")
FIXTURES = MODULE / "internal/testsetup/relationships/testdata"
TRACE = "trace-a-system-invariant"
DEDICATED = "investigate-code-relationships"
SKILLS = ("stock", TRACE, DEDICATED)
RECOVERY = ("targeted", "tables")


def changes(skill, recovery):
    if skill not in SKILLS or recovery not in RECOVERY:
        raise ValueError("unregistered candidate")
    delta = {}
    if skill != "stock":
        directory = PLATFORM / "skills" / skill
        entry = directory / "SKILL.md"
        reference = directory / "references/callers.md"
        if (BASE / reference).exists() or (skill == DEDICATED and (BASE / directory).exists()):
            raise ValueError("candidate conflicts with the installed skill inventory")
        if skill == TRACE:
            body = (BASE / entry).read_bytes() + (FIXTURES / "pointer.md").read_bytes()
        else:
            body = (FIXTURES / "SKILL.md").read_bytes()
        delta[entry.as_posix()] = body.decode()
        delta[reference.as_posix()] = (FIXTURES / "callers.md").read_bytes().decode()
    if recovery == "tables":
        steps = PLATFORM / "host/next-steps/COMMAND_DATABASE_STOPPED.yaml"
        if not (BASE / steps).is_file():
            raise ValueError("missing recovery owner")
        delta[steps.as_posix()] = (FIXTURES / "tables.yaml").read_bytes().decode()
    return delta


def inventory(root):
    return {p.relative_to(root).as_posix(): sha256(p.read_bytes()).hexdigest()
            for p in sorted(root.rglob("*")) if p.is_file()}


def stage(root, skill, recovery):
    root = root.resolve()
    if root.is_relative_to(BASE):
        raise ValueError("stage outside the source config")
    delta = changes(skill, recovery)
    # Disk ReadDir is authoritative. A sparse overlay loses sibling units.
    before = inventory(BASE)
    root.mkdir()
    try:
        destination = root / "config"
        shutil.copytree(BASE, destination)
        expected = dict(before)
        for name, text in delta.items():
            path = destination / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(text.encode())
            expected[name] = sha256(text.encode()).hexdigest()
        if inventory(destination) != expected:
            raise ValueError("unexpected candidate config drift")
        return {"config_root": str(root), "skill": skill, "recovery": recovery,
                "config_sha256": sha256(json.dumps(expected, sort_keys=True).encode()).hexdigest(),
                "changes": {k: {"before": before.get(k), "after": expected[k]} for k in delta}}
    except BaseException:
        shutil.rmtree(root)
        raise


if __name__ == "__main__":
    parser = ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--root", type=Path)
    mode.add_argument("--changes", action="store_true")
    parser.add_argument("--skill", choices=SKILLS, required=True)
    parser.add_argument("--recovery", choices=RECOVERY, required=True)
    args = parser.parse_args()
    data = changes(args.skill, args.recovery) if args.changes else stage(args.root, args.skill, args.recovery)
    print(json.dumps(data, sort_keys=True))
