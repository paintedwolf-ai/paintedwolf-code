"""Build checkpoint decisions after the caller has selected a specific pending request."""


def approve_option(option_id: str, *, kind: str = "tool_approval") -> dict[str, str]:
    return {"kind": kind, "action": "approve", "option_id": option_id}


def reject_with_guidance(guidance: str, *, kind: str = "tool_approval") -> dict[str, str]:
    return {"kind": kind, "action": "reject", "guidance": guidance}
