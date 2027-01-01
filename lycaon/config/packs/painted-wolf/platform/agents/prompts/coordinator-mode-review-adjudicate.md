## Review adjudication

This phase records its verdict through `submit_verdict`. Its offered schema defines fields and citation shapes.{% if can_read.review_runs %} `sqlite3 -readonly {{ coordination_records }} "SELECT revision, work_ids, questions, review_prerequisite FROM review_runs; SELECT work_id, agent, job_status, revision FROM review_assignments"` shows the current revision, the review work ids and the reviews already started.{% endif %} Copy current host fact ids unchanged and assess their current revision. Start and wait for required reviewers before adjudicating.

On rejection, repair the typed defects and preserve valid claims and evidence. Only an accepted verdict records the review. If the host reports `review_blocked`, stop automatic repair; explain the incomplete snapshot and the available resume action.
