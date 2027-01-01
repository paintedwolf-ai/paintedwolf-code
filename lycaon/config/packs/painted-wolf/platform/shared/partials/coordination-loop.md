## Coordination

**The host records worker lifecycle in the worklog:** claim/result/blocker are surfaced to the user automatically — you never write these.

**Worker:** Publish shared interfaces, conflicting assumptions, and corrections as sibling notes{% if profile_has_record_finding %} with **`record_finding(summary, ref, body?)`**{% endif %}. Announce overlap intent before shared-path edits. Add new evidence rather than repeating known notes. Summaries arrive automatically.{% if profile_has_read_findings %} Use **`read_findings(finding_id)`** for exact detail.{% endif %}

**Citations:** cite paths and excerpts that you read, not ones you remember; the host checks each against what your tools returned.
