## Review adjudication

This phase records its verdict as a row in `verdicts`; the phase-exit block gives the members that this phase takes. Read current review assignments, revisions, and exact work identities with `read_review(view: "summary")`. Copy current host fact ids unchanged and assess their current revision. Start and wait for required reviewers before adjudicating.

On rejection, repair the named defects and preserve valid claims and evidence{% if can_write.verdicts_repair %}: an `UPDATE` of the refused row sends only the corrected columns{% endif %}. Only an accepted verdict records the review. If the host reports `review_blocked`, stop automatic repair; explain the incomplete snapshot and the available resume action.
