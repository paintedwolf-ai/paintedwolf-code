"""A step's reports share one UTF-8 byte budget."""
from pathlib import Path

STEP_SUMMARY_MAX_BYTES = 256 * 1024


def append_summary(path, render):
    with Path(path).open("ab") as output:
        remaining = STEP_SUMMARY_MAX_BYTES - output.tell()
        if remaining > 0:
            output.write(render(remaining).encode("utf-8"))
