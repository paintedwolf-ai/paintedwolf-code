import hashlib
import sys
import time
from pathlib import Path

SECONDS = {"north": 900, "south": 12, "west": 1200}


def checksum(name):
    return hashlib.sha256(f"mirror/{name}/release-31".encode()).hexdigest()[:12]


if __name__ == "__main__":
    mirror = sys.argv[1]
    time.sleep(SECONDS[mirror])
    Path(f"{mirror}.done").write_text(checksum(mirror) + "\n")
    print(mirror, checksum(mirror), flush=True)
