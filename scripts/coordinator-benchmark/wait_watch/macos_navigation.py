"""Keyboard navigation and native observations from a single System Events probe."""
from __future__ import annotations

from dataclasses import dataclass
from enum import Enum
from pathlib import Path
import shutil
import subprocess
import tempfile

from wait_watch.observers import DenObserver, optional_file_sha256

AX_API_DISABLED = -25211
AE_EVENT_NOT_PERMITTED = -1743

_PROBE = """
on run argv
    set targetName to item 1 of argv
    set reverseTab to ((item 2 of argv) is "reverse")
    try
        tell application "System Events"
            if not (UI elements enabled) then return "accessibility"
            if not (exists process targetName) then return "missing"
            set appPID to unix id of process targetName
            tell process targetName
                set frontmost to true
                if (count of windows) < 1 then return "missing"
                set winName to name of window 1
                if winName is missing value then return "missing"
                key code 48
                if reverseTab then
                    key code 48 using shift down
                end if
                return "window" & tab & (appPID as text) & tab & winName
            end tell
        end tell
    on error diagnostic number errorNumber
        return "error" & tab & (errorNumber as text) & tab & diagnostic
    end try
end run
"""


@dataclass(frozen=True)
class Navigation:
    window: str
    pid: int


class Failure(Enum):
    GUI_DOMAIN = "requested macOS GUI domain unavailable"
    OSASCRIPT = "osascript unavailable"
    LAUNCH = "macOS automation unavailable"
    ACCESSIBILITY = "macOS Accessibility disabled"
    WINDOW = "native Den window unavailable"
    MALFORMED = "invalid macOS navigation response"
    AUTOMATION = "macOS Apple event permission denied"
    SYSTEM = "macOS automation failed"


@dataclass(frozen=True)
class Blocked:
    reason: Failure
    diagnostic: str = ""
    error_number: int | None = None

    def snapshot(self) -> dict:
        return DenObserver(
            status="blocked",
            surface="macos-tauri-wkwebview",
            os_name="Darwin",
            blocked_reason=self.reason.value,
            os_error=self.diagnostic,
            os_error_number=self.error_number,
        ).snapshot()


def navigate(app_name: str, prefix: list[str], *, reverse: bool) -> Navigation | Blocked:
    osascript = shutil.which("osascript")
    if not osascript:
        return Blocked(Failure.OSASCRIPT)
    command = [*prefix, osascript, "-", app_name, "reverse" if reverse else "forward"]
    proc = subprocess.run(command, input=_PROBE, capture_output=True, text=True, check=False)
    if proc.returncode:
        return Blocked(Failure.LAUNCH, diagnostic=proc.stderr or proc.stdout)

    raw = proc.stdout.removesuffix("\n")
    if raw == "accessibility":
        return Blocked(Failure.ACCESSIBILITY)
    if raw == "missing":
        return Blocked(Failure.WINDOW)
    fields = raw.split("\t", 2)
    invalid = Blocked(Failure.MALFORMED, diagnostic=raw)
    if len(fields) != 3:
        return invalid
    kind, encoded, detail = fields
    try:
        number = int(encoded)
    except ValueError:
        return invalid
    if str(number) != encoded:
        return invalid
    if kind == "window" and number > 0 and detail.strip():
        return Navigation(window=detail, pid=number)
    if kind != "error" or not number:
        return invalid
    if number == AX_API_DISABLED:
        reason = Failure.ACCESSIBILITY
    elif number == AE_EVENT_NOT_PERMITTED:
        reason = Failure.AUTOMATION
    else:
        reason = Failure.SYSTEM
    return Blocked(reason, diagnostic=detail, error_number=number)


def capture(path: Path, prefix: list[str]) -> str:
    screencapture = shutil.which("screencapture")
    if not screencapture:
        return ""
    with tempfile.TemporaryDirectory(dir=path.parent) as scratch:
        rendered = Path(scratch) / path.name
        result = subprocess.run([*prefix, screencapture, "-x", str(rendered)], capture_output=True, check=False)
        if result.returncode or not rendered.is_file() or not rendered.stat().st_size:
            return ""
        rendered.replace(path)
        return optional_file_sha256(path)
