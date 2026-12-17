package migrations

import (
	"context"
	"database/sql"
)

// Released journals carried at most one of recovery and host_signal, and each
// shape had one owner. The kinds are the stored discriminator values, fixed by
// this upgrade; a journal with both payloads keeps no inferred owner.
const releasedJournalShape = `
SET input_json = json_set(input_json, '$.turn_kind',
  CASE
    WHEN json_extract(NULLIF(input_json,''), '$.recovery') IS NOT NULL THEN 'recovery'
    WHEN json_extract(NULLIF(input_json,''), '$.host_signal') IS NOT NULL THEN 'host_signal'
    ELSE 'user'
  END)
WHERE json_type(NULLIF(input_json,'')) = 'object'
  AND json_type(NULLIF(input_json,''), '$.turn_kind') IS NULL
  AND (json_extract(NULLIF(input_json,''), '$.recovery') IS NULL
       OR json_extract(NULLIF(input_json,''), '$.host_signal') IS NULL);
`

// Released answers used the form requested by the run.
const releasedAnswerForm = `
UPDATE workflow_runs
SET vars_json = json_set(vars_json, '$.coordinator_ask.answer_type',
                         json_extract(NULLIF(vars_json,''), '$.coordinator_ask.response_type'))
WHERE json_extract(NULLIF(vars_json,''), '$.coordinator_ask.state') = 'answered'
  AND json_type(NULLIF(vars_json,''), '$.coordinator_ask.answer_type') IS NULL
  AND json_type(NULLIF(vars_json,''), '$.coordinator_ask.response_type') = 'text';
`

func JournalDiscriminators() Part {
	const submissions = "UPDATE prompt_submissions " + releasedJournalShape
	const turns = "UPDATE turns " + releasedJournalShape
	return Part{Source: []byte(submissions + turns + releasedAnswerForm), Apply: func(ctx context.Context, tx *sql.Tx) error {
		for _, statement := range []string{submissions, turns, releasedAnswerForm} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		return nil
	}}
}
