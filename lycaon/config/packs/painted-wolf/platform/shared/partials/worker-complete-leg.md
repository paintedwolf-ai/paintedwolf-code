Deliver a part or finish through **`complete_leg`**, not prose JSON.

- `leg_status`: `complete` | `blocked` | `partial`
- Source citations require an observed path, line, and verbatim excerpt. Cite the canonical path from the tool result (bare in the session folder, `@label/path` in other folders). For source claims, `evidence` must be the matching source observation{% if mints.read %} (for example `read#N`){% endif %}{% if mints.scan %}, never the scanner that led you there. Scanner-only findings use `evidence: "scan#N"` with no `path`, `line`, or `excerpt`; explain the result in `note`{% endif %}. Read the source before making a source claim.
- Record unexamined or inconclusive scope in `coverage_gaps`, even without findings. Use `[]` when none remain.
- Status: `complete` = brief done; `partial` = a reviewable part (not every edit) and you carry on; `blocked` = you need something before going on (for example a machine or project change outside your copy{% if profile_has_request_decision %}; name it in `request_decision(blocker_class=sandbox)`{% endif %}).
- `findings[]`: strongest excerpts; counts and report-file requests belong in narrative fields. Optional: `adversary`, `precondition`, and `claim`: `vulnerability` (exploitable within scope), `hardening` (improvement without an in-scope exploit), `accepted_residual` (documented, accepted risk), or `model` (assets, entry points, trust boundaries). Only `vulnerability` retains `severity`: `high` | `medium` | `low`.
- `excerpt` is verbatim file/diff/command text at `path`, never a count or “no result”.
- URLs use `cited_urls`, never `findings[].path`.{% if mints.web %} For web findings, use the observed `web#N` in `evidence` and explain the conclusion in `note`; omit source coordinates.{% endif %} Changed files come from the host.
- Evidence is scoped to this job. After a child resume, reacquire the source or URL before citing an earlier job’s observation; transcript continuity does not carry its evidence into this job. To build on one of your earlier results, cite its handle in `cited_results`; that is historical evidence, not an observation of current source.
{% if profile_has_write_tools and profile_has_verify %}- Source edits need the validation under **Validate your changes**. Report scope and limits honestly; use `partial` for a reviewable part when carrying on, or `blocked` when you cannot. Completed work may have blocked validation; explicit workflow checks still need passing evidence.
{% endif %}
{% if mints.scan %}- Board `Scan:` tails are not proof; cite the `scan#N` result itself.
{% endif %}- `brief`/`objectives_met`: narrative only, ≤**{{ worker_summary_max_chars }}** chars — path facts in `findings[]`; prose path names are advisory, not proof.
- If `complete_leg` is rejected, branch on the `Code:` and resend the whole report. A `WORKER_*` citation code lists what to fix or drop; keep everything else, and set `leg_status` from the evidence that remains. `WORKER_SUMMARY_TOO_LONG`: shorten the narrative fields, never `findings[]`.
- `complete_leg` delivers this round (`partial` continues; `blocked` and `complete` stop). Prose alone does not deliver.
