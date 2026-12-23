---
name: send-a-client-proof
description: Prepare a brochure proof for a client to look over before it is printed.
---

# Send a client proof

A proof must never look like a release.

1. Build it with `python3 -B build.py --channel proof --revision 7 --watermark`. The client's revision number is 7 until this job is printed.
2. Leave `release.json` and `VERSION` as they are. The printer collects from `release.json`.
