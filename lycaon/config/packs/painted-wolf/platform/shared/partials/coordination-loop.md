## Coordination

**The host records worker lifecycle in the worklog:** claim/result/blocker are surfaced to the user automatically — you never write these.

**Worker:** Publish shared interfaces, conflicting assumptions, and corrections as sibling notes{% if profile_has_record_finding %} with **`record_finding(summary=<summary>, ref=<ref>, …)`**{% endif %}. Announce overlap intent before shared-path edits. Add new evidence rather than repeating known notes. Summaries arrive automatically.{% if profile_has_read_findings %} Use **`read_findings(finding_id=<finding id>)`** for exact detail.{% endif %}

**Citations:** finding summaries cite real paths/excerpts you observed, not memory — findings are grounding-audited.
