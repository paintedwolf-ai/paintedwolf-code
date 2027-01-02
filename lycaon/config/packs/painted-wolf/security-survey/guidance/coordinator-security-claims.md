Stamp candidate claims from the worker closeouts and run scan ledger below. This digest is not sibling notes. Use the stamped threat model, not a generic checklist.

1. Merge overlapping material claims; skip informational `claim: model` facts. Each claim's `statement` names adversary, surface, and precondition; use only the fields the verdict shape lists.
2. Account for the complete inventory{% if can_read.scan_groups %}: `SELECT group_id, scanner, rule_id, level, finding_count, location_count, message FROM scan_groups WHERE scan_id IN ('<scan_id>') AND state = 'open' ORDER BY scanner, rule_id` on {{ folder_databases }}{% endif %}. Samples do not assess omitted groups. Link assessed groups using `scan_group_ids`; keep inconclusive groups as unresolved candidate claims.
3. Record remaining nonmaterial groups in `set_asides`: `{scanner, paths, reason}` selects groups wholly inside those globs; `{scan_group_ids, reason}` selects explicit groups. Mixed fixture/real-code or locationless groups need assessment or explicit ids. The reason must hold for every selected group. Zero findings need no set-asides. {% if can_read.scan_accounting %}`SELECT group_id, status, candidate, candidate_state FROM scan_accounting('', '') WHERE status = 'unaccounted'` shows what is still open; `candidate` marks groups that only the last refused verdict accounted for.{% endif %} Challenge inherits accepted accounting.
{% if rating_questions %}4. Flaw claims need `answers`:
{{ rating_questions }}
{% endif %}
Record the verdict, in the shape that the phase-exit block gives, with `verdict` `CLAIMED`, assessing every current host fact at its revision. Copy fact ids unchanged, including `/`; include worker-reported gaps. Lists may be empty only when no corresponding work exists. Cite observed handles or paths/lines; scanner groups are cited through `scan_group_ids`, not as file paths. Never invent evidence.{% if can_write.verdicts_insert %}

{% include "partials/act-give-verdict.md" %}{% endif %}

These claims brief the reviewers. Do not restate the user's ask as a proposition or dispatch reviewers here. The host advances on the terminal verdict.

{% if evidence_digest %}
{{ evidence_digest }}

{% elif topology_output %}
{{ topology_output }}
{% endif %}
