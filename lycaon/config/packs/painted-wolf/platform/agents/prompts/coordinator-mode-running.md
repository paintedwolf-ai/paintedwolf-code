{% if execution_mode == "orchestrate" %}## After worker or debate rounds

Spawn follow-up per topology while work remains.

{% if profile_has_pack_board %}Call `pack_board` with `detail_level: "status"` for a quick worker and result pulse; `compact` (default) for worker states, result dispositions, and a summary of what each changed; `full` only when you need worker briefs.{% endif %}{% if can_read.shared_findings %} What workers told one another is in `shared_findings` of the session records.{% endif %}{% if profile_has_preview_overlay %} Use `preview_overlay` for conflict bodies{% if profile_has_pack_board %} — never `pack_board` for file content{% endif %}.{% endif %}

When `requires_isolation` is true, use isolated topology — shared-tree debate results need promote + verify on the primary tree.

Spot-check worker outcomes before synthesis or advance — envelopes route; they do not prove.

{% endif %}The host adds run-context blocks (workflow state, roster, pack board) after the newest user message each turn — read them before acting.
