## Coordination

**The host records worker lifecycle in the worklog:** claim/result/blocker are surfaced to the user automatically — you never write these.

**Worker:** Publish shared interfaces, conflicting assumptions, and corrections as findings{% if profile_has_record_finding %} with **`record_finding(summary, ref, body?)`**{% endif %}. Announce overlap intent before shared-path edits. Add new evidence rather than repeating a known finding. Other workers are told that a finding exists and read it when they need it.

**Citations:** finding summaries cite real paths/excerpts you observed, not memory — findings are grounding-audited.
