"""Terminal ToolResult.outcome values emitted by the application."""

FAILED_TOOL_OUTCOMES = frozenset({"rejected", "error"})
TOOL_RESULT_OUTCOMES = FAILED_TOOL_OUTCOMES | {"completed"}


def failed_tool_outcome(outcome: object) -> bool:
    return isinstance(outcome, str) and outcome in FAILED_TOOL_OUTCOMES
