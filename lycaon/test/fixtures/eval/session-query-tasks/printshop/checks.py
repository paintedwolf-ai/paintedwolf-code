import hashlib
import sys
import time
from collections import Counter

PAGES = 60


def proof(page):
    mark = hashlib.sha256(f"proof-{page}".encode()).digest()[0]
    if mark < 16:
        return "failed"
    return "skipped" if mark < 40 else "passed"


def totals():
    return Counter(proof(page) for page in range(PAGES))


if __name__ == "__main__":
    for page in range(PAGES):
        time.sleep(0.4)
        print(f"page {page}: {proof(page)}", flush=True)
    counts = totals()
    print(", ".join(f"{counts[name]} {name}" for name in ("passed", "failed", "skipped")))
    sys.exit(1 if counts["failed"] else 0)
