## Review adjudication

This phase records its verdict as a row in `verdicts`; the phase-exit block gives the members that this phase takes.{% if can_read.review_runs %} `sqlite3 -readonly {{ coordination_records }} "SELECT revision, work_ids, questions, review_prerequisite FROM review_runs; SELECT work_id, agent, job_status, revision FROM review_assignments"` shows the current revision, the review work ids and the reviews already started.{% endif %} Copy current host fact ids unchanged and assess their current revision. Start and wait for required reviewers before adjudicating.

On rejection, repair the named defects and preserve valid claims and evidence{% if can_write.verdicts_repair %}: an `UPDATE` of the refused row sends only the corrected columns{% endif %}. Only an accepted verdict records the review. If the host reports `review_blocked`, stop automatic repair; explain the incomplete snapshot and the available resume action.
