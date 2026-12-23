import hashlib
import os
import time
from pathlib import Path

ROUND = (("returns", 3), ("inbox", 20), ("returns", 2), ("inbox", 15))


def parcel(stop):
    return f"parcel-{hashlib.sha256(f'round-7-stop-{stop}'.encode()).hexdigest()[:8]}.json"


def deliver(folder, name):
    Path(folder).mkdir(exist_ok=True)
    draft = Path(f".{name}")
    draft.write_text('{"kilos": 2}\n')
    os.replace(draft, Path(folder, name))


if __name__ == "__main__":
    for stop, (folder, seconds) in enumerate(ROUND):
        time.sleep(seconds)
        deliver(folder, parcel(stop))
