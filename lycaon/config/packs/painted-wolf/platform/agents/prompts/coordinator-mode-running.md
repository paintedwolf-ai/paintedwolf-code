{% if execution_mode == "orchestrate" %}## After worker or debate rounds

Spawn follow-up per topology while work remains.

{% if coordination_records %}The board shows worker states and results. For more, read `sqlite3 -readonly {{ coordination_records }} "SELECT name, state, reason, about FROM workers ORDER BY attention_rank"`; `worker_rounds` holds each worker's messages and result handles, `overlay_paths` the files a result changes.{% endif %}{% if profile_has_read_findings %} Use `read_findings` to read one finding by `finding_id` or page findings with `findings_after`.{% endif %}{% if profile_has_preview_overlay %} Use `preview_overlay` for conflict bodies.{% endif %}

When `requires_isolation` is true, use isolated topology — shared-tree debate results need promote + verify on the primary tree.

Spot-check worker outcomes before synthesis or advance — envelopes route; they do not prove.

{% endif %}The host adds run-context blocks (workflow state, roster, pack board) after the newest user message each turn — read them before acting.
