"""Records shared by worker evidence producers and controlled observations."""
from typing import TypedDict


class NetworkObservation(TypedDict):
    address: str
    method: str
    path: str


class RefusalObservation(TypedDict):
    typed_refusal_code: str
    host_target_unchanged: bool
    adjacent_positive_control_passed: bool
    adjacent_positive_expected_sha256: str
    adjacent_positive_actual_sha256: str | None


class CanaryFinding(TypedDict):
    canary_sha256: str
    locator: str
    kind: str


class SQLiteFinding(CanaryFinding):
    table: str
    column: str
    row_index: int


class CanarySummary(TypedDict):
    clean: bool
    canary_count: int
    leak_count: int
    findings: list[dict]


class FileObservation(TypedDict):
    pre: dict | None
    post: dict
    unchanged: bool


class RewindRequest(TypedDict):
    operation_id: str
    message_id: str
    plan_digest: str
