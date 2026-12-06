"""Real installed-product X11 image clipboard paste verification via AT-SPI."""
from __future__ import annotations

import hashlib
import struct
import subprocess
import tempfile
import time
from typing import Callable
import zlib

from .desktop_ui import DesktopUI, retry_inventory
from .records import CaseFailed, CaseUnavailable

_PASTED_IMAGE_FILENAME = "Pasted image.png"
_REMOVE_IMAGE_BUTTON_NAME = f"Remove {_PASTED_IMAGE_FILENAME}"
_CLEAR_ALL_BUTTON_NAME = "Clear all"
_CORRUPT_PNG_PAYLOAD = b"not-a-valid-png-clipboard-payload"
_REJECT_MARKERS = (
    "could not be read",
    "too large to paste",
    "unsupported",
)


def build_deterministic_png(width: int = 16, height: int = 16) -> bytes:
    """Build a deterministic valid RGB PNG using only the Python standard library."""
    if width <= 0 or height <= 0:
        raise ValueError("PNG dimensions must be positive")

    def _chunk(tag: bytes, data: bytes) -> bytes:
        crc = zlib.crc32(tag + data) & 0xFFFFFFFF
        return struct.pack("!I", len(data)) + tag + data + struct.pack("!I", crc)

    # Filter byte 0 (None) + RGB pixels with a deterministic gradient pattern.
    rows = bytearray()
    for y in range(height):
        rows.append(0)
        for x in range(width):
            rows.extend(((x * 16) & 0xFF, (y * 16) & 0xFF, 0x80))
    ihdr = struct.pack("!IIBBBBB", width, height, 8, 2, 0, 0, 0)
    idat = zlib.compress(bytes(rows), level=6)
    return b"\x89PNG\r\n\x1a\n" + _chunk(b"IHDR", ihdr) + _chunk(b"IDAT", idat) + _chunk(b"IEND", b"")


def set_x11_clipboard_bytes(
    payload: bytes,
    mime_type: str,
    env: dict[str, str],
    xclip_bin: str,
) -> None:
    """Stage binary bytes onto X11 CLIPBOARD under mime_type without pipe-FD deadlock."""
    # Never pass stderr=subprocess.PIPE (or stdout=subprocess.PIPE) to xclip -i:
    # xclip forks a background selection-owner daemon that inherits open pipe FDs.
    with tempfile.TemporaryFile() as stderr_file:
        proc = subprocess.Popen(
            [xclip_bin, "-selection", "clipboard", "-t", mime_type, "-i"],
            stdin=subprocess.PIPE,
            stdout=subprocess.DEVNULL,
            stderr=stderr_file,
            env=env,
        )
        assert proc.stdin is not None
        try:
            proc.stdin.write(payload)
            proc.stdin.close()
        except BrokenPipeError:
            pass
        try:
            rc = proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
            raise CaseUnavailable("xclip-image-clipboard-write-timed-out") from None
        if rc != 0:
            stderr_file.seek(0)
            stderr = stderr_file.read(200)
            raise CaseUnavailable(
                f"xclip-image-clipboard-write-failed: rc={rc} stderr={stderr!r}"
            )


def read_x11_clipboard_bytes(mime_type: str, env: dict[str, str], xclip_bin: str) -> bytes:
    """Read raw bytes from X11 CLIPBOARD for the requested MIME target."""
    result = subprocess.run(
        [xclip_bin, "-selection", "clipboard", "-t", mime_type, "-o"],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=env,
        timeout=5,
        check=False,
    )
    return b"" if result.returncode != 0 else bytes(result.stdout)


def read_x11_clipboard_targets(env: dict[str, str], xclip_bin: str) -> list[str]:
    """List advertised X11 CLIPBOARD TARGETS."""
    result = subprocess.run(
        [xclip_bin, "-selection", "clipboard", "-t", "TARGETS", "-o"],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=env,
        timeout=5,
        check=False,
    )
    if result.returncode != 0:
        return []
    return [
        line.strip()
        for line in result.stdout.decode("utf-8", errors="replace").splitlines()
        if line.strip()
    ]


def _node_text_snippet(node) -> str:
    try:
        text_iface = node.queryText()
        if text_iface is None:
            return ""
        count = text_iface.characterCount
        if isinstance(count, int) and count > 0:
            return text_iface.getText(0, min(count, 256))
    except Exception:
        return ""
    return ""


def scan_image_attachment_controls(ui: DesktopUI, scan_deadline: float) -> dict:
    """Inspect visible AT-SPI nodes of the installed app for pasted image attachment controls."""
    button_role = int(getattr(ui.api, "ROLE_PUSH_BUTTON", 43))
    remove_button = None
    clear_button = None
    image_label_present = False
    attach_count_label = None
    reject_texts: list[str] = []

    for _, window in ui.windows(scan_deadline):
        for node in ui.descendants(window, scan_deadline):
            if not ui.visible(node):
                continue
            name = (getattr(node, "name", "") or "").strip()
            role = int(node.getRole())
            if role == button_role:
                if name == _REMOVE_IMAGE_BUTTON_NAME and remove_button is None:
                    remove_button = node
                elif name == _CLEAR_ALL_BUTTON_NAME and clear_button is None:
                    clear_button = node
            text_value = name or _node_text_snippet(node).strip()
            if _PASTED_IMAGE_FILENAME in text_value:
                image_label_present = True
            if "attached" in text_value.lower() and attach_count_label is None:
                attach_count_label = text_value
            lowered = text_value.lower()
            if any(marker in lowered for marker in _REJECT_MARKERS):
                if text_value not in reject_texts:
                    reject_texts.append(text_value)

    return {
        "remove_button": remove_button,
        "clear_button": clear_button,
        "image_label_present": image_label_present,
        "attach_count_label": attach_count_label,
        "reject_texts": reject_texts,
    }


def _poll_image_attachment(
    ui: DesktopUI,
    *,
    want_present: bool,
    timeout: float,
) -> dict:
    deadline = time.monotonic() + timeout
    last_scan: dict = {
        "remove_button": None,
        "clear_button": None,
        "image_label_present": False,
        "attach_count_label": None,
        "reject_texts": [],
    }
    while ui.app.process.poll() is None:
        now = time.monotonic()
        # Give each AT-SPI tree walk a full per-scan budget so short outer polling
        # windows (e.g. negative_wait or the tail of positive_timeout) never cut off
        # ui.descendants() mid-traversal with normal-native-control-observation-deadline.
        scan_deadline = now + 5.0
        try:
            last_scan = scan_image_attachment_controls(ui, scan_deadline)
        except CaseUnavailable:
            raise
        except Exception as error:
            if retry_inventory(ui.app, error):
                if now >= deadline:
                    break
                time.sleep(0.05)
                continue
            raise CaseUnavailable("installed-app-image-attachment-inventory-unavailable") from None
        present = last_scan["remove_button"] is not None
        if present == want_present:
            return last_scan
        if time.monotonic() >= deadline:
            break
        time.sleep(0.1)
    return last_scan


def verify_image_clipboard_paste(
    ui: DesktopUI,
    env: dict[str, str],
    xclip_bin: str,
    send_paste: Callable[[], str],
    *,
    negative_wait: float = 0.6,
    positive_timeout: float = 5.0,
    remove_timeout: float = 3.0,
) -> dict:
    """Verify negative-control corrupt PNG rejection, valid PNG paste attachment, and chip removal."""
    obs: dict = {
        "baseline_image_chip_present": False,
        "negative_control_corrupt_png_rejected": False,
        "staged_png_bytes": 0,
        "staged_png_sha256": "",
        "clipboard_targets": [],
        "clipboard_png_readback_matched": False,
        "image_chip_observed": False,
        "clear_all_observed": False,
        "image_label_observed": False,
        "attach_count_label": None,
        "reject_texts": [],
        "chip_removed_after_click": False,
    }

    # 1. Baseline check: no pasted image attachment chip before image paste.
    baseline = _poll_image_attachment(ui, want_present=False, timeout=0.5)
    obs["baseline_image_chip_present"] = baseline["remove_button"] is not None
    if obs["baseline_image_chip_present"]:
        raise CaseFailed("installed app unexpectedly showed a pasted image attachment chip before image paste")

    # 2. Negative control: corrupt/non-PNG bytes under image/png must NOT attach a valid image chip.
    set_x11_clipboard_bytes(_CORRUPT_PNG_PAYLOAD, "image/png", env, xclip_bin)
    send_paste()
    neg_scan = _poll_image_attachment(ui, want_present=True, timeout=negative_wait)
    if neg_scan["remove_button"] is not None:
        raise CaseFailed("installed app attached a chip for corrupt non-PNG X11 CLIPBOARD payload")
    obs["negative_control_corrupt_png_rejected"] = True

    # 3. Positive control: stage deterministic valid 16x16 PNG onto X11 CLIPBOARD.
    png_bytes = build_deterministic_png(16, 16)
    png_sha256 = hashlib.sha256(png_bytes).hexdigest()
    obs["staged_png_bytes"] = len(png_bytes)
    obs["staged_png_sha256"] = png_sha256

    set_x11_clipboard_bytes(png_bytes, "image/png", env, xclip_bin)
    targets = read_x11_clipboard_targets(env, xclip_bin)
    readback = read_x11_clipboard_bytes("image/png", env, xclip_bin)
    obs["clipboard_targets"] = targets
    obs["clipboard_png_readback_matched"] = (
        "image/png" in targets
        and len(readback) == len(png_bytes)
        and hashlib.sha256(readback).hexdigest() == png_sha256
    )
    if not obs["clipboard_png_readback_matched"]:
        raise CaseUnavailable("xclip-image-clipboard-readback-mismatch")

    # Send Ctrl+V into the focused installed app composer and observe attachment chip via AT-SPI.
    obs["image_paste_target_window_id"] = send_paste()
    pos_scan = _poll_image_attachment(ui, want_present=True, timeout=positive_timeout)
    obs["image_chip_observed"] = pos_scan["remove_button"] is not None
    obs["clear_all_observed"] = pos_scan["clear_button"] is not None
    obs["image_label_observed"] = bool(pos_scan["image_label_present"])
    obs["attach_count_label"] = pos_scan["attach_count_label"]
    obs["reject_texts"] = list(pos_scan["reject_texts"])

    if pos_scan["reject_texts"]:
        raise CaseFailed(
            f"installed app rejected valid pasted X11 CLIPBOARD PNG: {pos_scan['reject_texts']}"
        )
    if pos_scan["remove_button"] is None:
        raise CaseFailed(
            "installed app composer did not attach pasted X11 CLIPBOARD PNG image via AT-SPI"
        )

    # 4. Interactive confirmation: click the AT-SPI Remove button and verify the chip disappears.
    try:
        action = pos_scan["remove_button"].queryAction()
        removed_clicked = action is not None and action.nActions > 0 and action.doAction(0) is True
    except Exception as error:
        raise CaseFailed(
            f"installed app pasted image remove button AT-SPI doAction failed: {type(error).__name__}: {error}"
        ) from None
    if not removed_clicked:
        raise CaseFailed("installed app pasted image remove button did not accept AT-SPI activation")

    after_remove = _poll_image_attachment(ui, want_present=False, timeout=remove_timeout)
    obs["chip_removed_after_click"] = after_remove["remove_button"] is None
    if not obs["chip_removed_after_click"]:
        raise CaseFailed("installed app pasted image attachment chip did not clear after Remove click")

    return obs
