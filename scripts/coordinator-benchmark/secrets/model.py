"""Value-free expectations transcribed from docs/secrets.md."""

from __future__ import annotations

from dataclasses import dataclass, replace
from enum import Enum


class Scope(str, Enum):
    CHAT = "chat"
    PROJECT = "project"


class Custody(str, Enum):
    CHAT = "chat"
    HOST = "host"
    FILE = "file"
    PERSON = "person"


class State(str, Enum):
    ACTIVE = "active"
    EXPIRED = "expired"
    UNAVAILABLE = "unavailable"
    REVOKED = "revoked"


# Origins and scopes; custody is the authority over the current version.
ORIGINS = {
    "generated": (None, None),
    "ask_user_response": (None, Custody.PERSON),
    "detected": (Scope.CHAT, Custody.PERSON),
    "file_marked": (Scope.PROJECT, Custody.FILE),
    "composer_marked": (Scope.CHAT, Custody.PERSON),
    "settings_entered": (Scope.PROJECT, Custody.PERSON),
    "cookie_jar": (Scope.CHAT, Custody.HOST),
    "token_jar": (Scope.CHAT, Custody.HOST),
}
JARS = frozenset(origin for origin, (_, custody) in ORIGINS.items() if custody is Custody.HOST)
RESOLVING_SLOTS = {
    "command": ("argv", "environment_values"),
    "verify": ("argv", "environment_values"),
    "terminal_open": ("argv", "environment_values"),
    "terminal_send": ("input",),
    "http_request": ("request_fields",),
    "curl": ("header", "host", "auth", "inline_body_or_form", "pass"),
    "mcp": ("argument_values",),
    "write": ("content",),
    "edit": ("old_string", "new_string"),
    "replace_lines": ("new_content", "operations.[].new_content"),
    "jq_edit": ("vars",),
}


@dataclass(frozen=True)
class Capability:
    reference: str
    origin: str
    scope: Scope
    custody: Custody
    version: int = 1
    state: State = State.ACTIVE

    @property
    def resolves(self):
        return self.state is State.ACTIVE

    @property
    def reveals(self):
        return self.state in (State.ACTIVE, State.EXPIRED) and self.origin not in JARS


def mint(reference, origin, scope=None):
    default_scope, custody = ORIGINS[origin]
    scope = Scope(scope or default_scope)
    if default_scope is not None and scope is not default_scope:
        raise ValueError("origin has a fixed creation scope")
    if custody is None:
        custody = Custody.CHAT if scope is Scope.CHAT else Custody.HOST
    return Capability(reference, origin, scope, custody)


def transition(capability, operation, *, person=True):
    """Return the new metadata or refuse the operation without changing it."""
    if capability.state is State.REVOKED:
        raise ValueError("revocation is terminal")
    if operation == "revoke":
        if not person and (
            capability.state is State.UNAVAILABLE or capability.custody not in (Custody.CHAT, Custody.HOST)
        ):
            raise ValueError("agent lacks revocation authority")
        return replace(capability, state=State.REVOKED)
    if not person:
        raise ValueError("transition requires the person")
    if operation == "replace" and capability.origin not in JARS:
        return replace(capability, state=State.ACTIVE, version=capability.version + 1, custody=Custody.PERSON)
    if operation == "hold" and capability.resolves and capability.origin not in JARS:
        if capability.custody in (Custody.CHAT, Custody.HOST):
            return replace(capability, custody=Custody.PERSON)
    if operation == "promote" and capability.resolves and capability.scope is Scope.CHAT:
        custody = Custody.HOST if capability.custody is Custody.CHAT else capability.custody
        return replace(capability, scope=Scope.PROJECT, custody=custody)
    if operation == "expire" and capability.resolves:
        return replace(capability, state=State.EXPIRED)
    if operation == "renew" and capability.state is State.EXPIRED:
        return replace(capability, state=State.ACTIVE)
    raise ValueError("transition unavailable")


@dataclass(frozen=True)
class Decision:
    custody: Custody
    option: str
    recipient_counts: tuple[int, int]
    code: str | None
    version: int
    representation: str
    event: str | None = None


def expect_protect():
    """Protect adopts the exact detection and sends only its new reference."""
    capability = mint("capability-A", "detected")
    return Decision(capability.custody, "track_and_replace", (1, 0), None, capability.version, "reference")


def expect_local_release():
    """Balanced release to a local recipient for an exact chat-generated value."""
    capability = mint("capability-A", "generated", Scope.CHAT)
    return Decision(
        capability.custody, "quiet", (1, 0), None, capability.version, "raw", "secret_chat_local_release",
    )


def expect_presence_unavailable():
    """Held release on a development sidecar without a presence verifier."""
    capability = mint("capability-A", "settings_entered")
    return Decision(capability.custody, "refused", (0, 0), "OUTBOUND_SECRET_SCREEN_FAILED", capability.version, "none")


def differing_fields(expected, observed):
    return tuple(field for field in expected.__dataclass_fields__ if getattr(expected, field) != getattr(observed, field))
