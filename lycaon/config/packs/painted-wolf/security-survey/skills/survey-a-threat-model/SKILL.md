---
name: survey-a-threat-model
description: Trace trust boundaries and classify security findings in source or a diff.
---

# Survey a threat model

For a scoped diff or code review, follow [review a change](references/review_a_change.md) within the requested scope.

1. Orient in the project.{% if can_read.scan_findings %} When the host supplies workflow scan ids, read `scan_runs` and `scan_findings` for exactly those; never replace them with other scans of the project.{% endif %}
2. Infer or restate the **target** threat model from this repo: system kind, who can reach it, how authentication works. Read `SECURITY.md` / deploy docs when present. Do not assume a public web app. Record the model as `claim: model` findings (facts, not issues).
3. Name assets (secrets, identity, data stores), entry points (HTTP, sockets, CLI, workers), and trust boundaries that matter **under that model**.
4. Treat every intended control as a hypothesis. Trace the reachable path from entry point through parsing, defaults, authentication/authorization, and the effectful sink. Inspect constructors, alternate callers, error paths, and bypass routes. A helper name, comment, or architecture description is not enforcement; identify the physical boundary and prove callers reach it. Cite the file and line with a short excerpt.
5. Classify each issue finding before any severity band:
   - `vulnerability` — exploitable by an in-scope adversary; include `adversary`, `precondition`, and `severity` (`high` / `medium` / `low`)
   - `hardening` — real improvement; not exploitable under the stated model; omit `severity`
   - `accepted_residual` — only if this repo documented the residual; omit `severity`
6. Adjudicate scan warnings from source without pre-classifying them as noise. Record only claims you grounded. Unreviewed areas and incomplete bound scans {% if can_write.deliveries_insert %}go in `remaining_risk`{% else %}are remaining risk{% endif %}, not issues. An empty vulnerability set is a successful closeout.
7. {% if can_write.deliveries_insert %}Finish with citation triples plus the optional `claim` / `adversary` / `precondition` / `severity` fields. Findings shared with other workers are not the result; deliver it:

{% include "partials/act-deliver.md" %}{% else %}Report each issue with its file, line and excerpt, its class, and for a vulnerability the adversary, the precondition and the severity.{% endif %}
