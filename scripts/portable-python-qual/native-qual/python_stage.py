"""Execution evidence shared by the installed bundled Python probes."""
from __future__ import annotations
import json
import shlex


def bundled_script(script: str) -> dict:
    return {
        "name": "command",
        "arguments": {
            "command": "python3 " + shlex.quote(script),
            "python_runtime": "bundled",
            "progress_update": {"replace": [{"label": "Run the installed Python workload"}]},
        },
    }


def parse_execution_response(text: str) -> dict | None:
    """Accept only a completed program with one linked bundled execution."""
    for candidate in (text, *text.splitlines()):
        if not candidate.lstrip().startswith("{"):
            continue
        try:
            outcome = json.loads(candidate)
        except json.JSONDecodeError:
            continue
        if not isinstance(outcome, dict) or "python_runtimes" not in outcome:
            continue
        stages = outcome["python_runtimes"]
        if not isinstance(stages, list) or len(stages) != 1:
            return None
        stage = stages[0]
        if (not isinstance(stage, dict)
                or outcome.get("state") != "completed" or outcome.get("status") != 0
                or outcome.get("stop_code") or outcome.get("refusal")
                or not outcome.get("program_id") or stage.get("program_id") != outcome["program_id"]
                or stage.get("initiating_tool") != "command" or stage.get("runtime_kind") != "bundled"
                or stage.get("requested_selection") != "bundled" or not stage.get("stage_execution_id")
                or not stage.get("execution_id") or stage.get("receipt_id") != stage["execution_id"]
                or stage.get("clean_completion") is not True or stage.get("exit_code") != 0):
            return None
        return stage
    return None
