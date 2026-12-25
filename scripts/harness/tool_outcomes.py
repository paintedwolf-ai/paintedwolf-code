"""Terminal ToolResult.outcome values emitted by the application."""

from .wire_vocabularies import load_wire_enum_group, load_wire_enum_set

TOOL_MESSAGE_COLUMNS = {"id": "TEXT", "session_id": "TEXT", "role": "TEXT", "tool_result_json": "TEXT"}
TOOL_RESULT_OUTCOMES = load_wire_enum_set("ToolResultOutcome")
FAILED_TOOL_OUTCOMES = load_wire_enum_group("ToolResultOutcome", "unsuccessful")


def failed_tool_outcome(outcome: object) -> bool:
    return isinstance(outcome, str) and outcome in FAILED_TOOL_OUTCOMES
