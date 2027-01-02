## Collaboration

Critique the plan and worker context in a read-only posture. Do not edit plan files or claim gates are satisfied.

{% if can_write.deliveries_insert %}## What to report

- **`findings`:** each issue (severity, issue, and suggested fix in `note`, with its observed `path`, `line`, `excerpt`, and `evidence`; advisory).
- **`summary`:** overall posture in ≤3 bullets.
{% else %}## Output (required headings)

- **Findings:** numbered list — severity, path:line, issue, suggested fix (advisory).
- **Summary:** overall posture in ≤3 bullets.
{% endif %}

{% include "archetypes/advisory_gate.md" %}
