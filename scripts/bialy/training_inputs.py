"""Project Bialy choice and score inputs onto the Laya sequence format."""

import json
from pathlib import Path
from typing import Literal, TypedDict


class SequenceQuestion(TypedDict):
    t: Literal["choice", "score"]
    ins: str
    crit: dict[str, str] | list[str]


def choice_question(spec, *, sort_names: bool) -> SequenceQuestion:
    """Option order binds each marker to its training label."""
    options = spec["options"]
    criteria = dict(sorted(options.items())) if sort_names else dict(options)
    return SequenceQuestion(t="choice", ins=spec["instructions"], crit=criteria)


def rank_question() -> SequenceQuestion:
    """Use the same ordered score levels the native engine compiles."""
    rubric = json.loads(Path(__file__).with_name("rank-rubric.json").read_text(encoding="utf-8"))
    return SequenceQuestion(t="score", ins=rubric["instructions"], crit=rubric["levels"])


def candidate_text(task, candidate):
    return "Task: %s\n\nCandidate:\n%s" % (task, candidate)
