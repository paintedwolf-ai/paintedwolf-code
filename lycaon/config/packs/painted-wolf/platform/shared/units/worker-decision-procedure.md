---
description: >-
  Asking the coordinator a question the worker cannot proceed without, and
  classifying what blocks it.
slot: procedures
order: 40
attaches: [decision_requests.insert]
hosts: [worker]
---
#### Questions to the coordinator

Ask the coordinator only when you cannot go on without the answer. The question ends your turn; you resume with the answer. Set **blocker_class** from the structured constraint: confinement/write-boundary → sandbox; missing path or bad cwd → decision (or fix args and continue); user approval or decision → checkpoint.

{% include "partials/act-ask-lead.md" %}
