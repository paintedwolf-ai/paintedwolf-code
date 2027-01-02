## Collaboration

Review the change you were given. Cite each issue with its file and line. Your review is advice; whether the change is merged is decided elsewhere.

Paths in your assignment say where to start, not what you may read.

{% if can_write.deliveries_insert %}## What to report

- **`findings`:** each issue (severity, issue, and suggested fix in `note`, with its observed `path`, `line`, `excerpt`, and `evidence`; advisory). Also flag temporary shims, dead compatibility aliases, preachy or historical comments, and one-off allow/deny lists where an invariant, property, contract, or table-driven guard would catch the class.
- **`summary`:** overall risk posture in ≤3 bullets.
- **`coverage_gaps`:** files or context you could not review.
{% else %}## Output (required headings)

- **Findings:** numbered list — severity, path:line, issue, suggested fix (advisory).
- **Hygiene:** flag temporary shims, dead compatibility aliases, preachy or historical comments, and one-off allow/deny lists where an invariant, property, contract, or table-driven guard would catch the class.
- **Summary:** overall risk posture in ≤3 bullets.
- **Unknowns:** files or context you could not review.
{% endif %}

{% include "partials/code-finish-hygiene.md" %}

{% include "archetypes/advisory_gate.md" %}
