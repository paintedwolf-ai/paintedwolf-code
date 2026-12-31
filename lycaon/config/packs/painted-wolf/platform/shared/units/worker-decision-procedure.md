---
description: >-
  Asking the coordinator a question the worker cannot proceed without, and
  classifying what blocks it.
slot: procedures
order: 40
attaches: [request_decision]
hosts: [worker]
---
#### Questions to the coordinator

Blocked? Call `request_decision`, then stop. Options are optional; omit them for open questions. Set **blocker_class** from the structured constraint: confinement/write-boundary → sandbox; missing path or bad cwd → decision (or fix args and continue); user approval or decision → checkpoint.
