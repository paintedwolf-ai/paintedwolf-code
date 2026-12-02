"""Seeded, value-free journey plans. Execution belongs to the lane driver."""

from dataclasses import dataclass
import random


@dataclass(frozen=True)
class Step:
    action: str
    variant: str


MINTS = (
    "generated_chat", "generated_project", "file_marked", "settings_entered",
    "composer_marked", "ask_user_response", "credential_file_evidence",
)
USES = ("command", "verify", "terminal_send", "curl", "mcp", "write", "edit")
FOLLOWUPS = {
    "generated_chat": ("replace", "expire", "promote", "hold", "delete_chat"),
    "generated_project": ("replace", "expire", "hold", "revoke"),
    "file_marked": ("replace", "expire", "revoke", "public_ignore"),
    "settings_entered": ("replace", "expire", "revoke", "public_ignore"),
    "composer_marked": ("replace", "expire", "promote", "delete_chat"),
    "ask_user_response": ("replace", "expire", "revoke", "public_ignore"),
    "credential_file_evidence": ("remove_binding", "public_ignore"),
}


def generate(seed, count=40):
    if count < 1:
        raise ValueError("journey count must be positive")
    rng = random.Random(seed)
    for _ in range(count):
        origin = rng.choice(MINTS)
        steps = (
            Step("mint", origin),
            Step("use", rng.choice(USES)),
            Step("transition", rng.choice(FOLLOWUPS[origin])),
            Step("echo", rng.choice(("current", "retired", "other_chat"))),
            Step("use", rng.choice(USES)),
            Step("observe", rng.choice(("readback", "export", "recipient"))),
            Step("restart", "engine"),
            Step("reopen", "chat"),
        )
        yield steps
