## Coordination

**The host records worker lifecycle in the worklog:** claim/result/blocker are surfaced to the user automatically — you never write these.

**Worker:** Publish shared interfaces, conflicting assumptions, and corrections as sibling notes{% if profile_has_record_finding %} with **`record_finding(summary, ref, body?)`**{% endif %}. Announce overlap intent before shared-path edits. Add new evidence rather than repeating known notes. Summaries arrive automatically.{% if profile_has_recall_shared_findings %} Use **`recall(record={view:"shared.findings",params:{finding_id}})`** for exact detail.{% endif %}

**Citations:** finding summaries cite real paths/excerpts you observed, not memory — findings are grounding-audited.
