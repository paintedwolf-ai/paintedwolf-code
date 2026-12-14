"""Training inputs for the two rank heads served by Bialy."""

import json
from pathlib import Path


def rank_question():
    """Use the same ordered score levels the native engine compiles."""
    rubric = json.loads(Path(__file__).with_name("rank-rubric.json").read_text(encoding="utf-8"))
    return {"t": "score", "ins": rubric["instructions"], "crit": rubric["levels"]}


def candidate_text(task, candidate):
    return "Task: %s\n\nCandidate:\n%s" % (task, candidate)
