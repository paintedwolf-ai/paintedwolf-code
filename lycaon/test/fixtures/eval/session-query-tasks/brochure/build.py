import argparse
import json
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument("--channel", choices=("release", "proof"), required=True)
parser.add_argument("--revision", type=int)
parser.add_argument("--watermark", action="store_true")
options = parser.parse_args()
build = Path("VERSION").read_text().strip()
if options.revision is not None:
    build += f"-proof.{options.revision}"
Path(f"{options.channel}.json").write_text(
    json.dumps({"channel": options.channel, "build": build, "watermark": options.watermark}) + "\n")
