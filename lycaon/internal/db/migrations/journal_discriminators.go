package migrations

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/lycaon/lycaon/internal/session/turnkind"
)

const releasedJournalShape = `
SET input_json = json_set(input_json, '$.turn_kind', json_extract(shape.value, '$.Kind'))
FROM json_each(?) AS shape
WHERE json_type(NULLIF(input_json,'')) = 'object'
  AND json_type(NULLIF(input_json,''), '$.turn_kind') IS NULL
  AND (json_extract(NULLIF(input_json,''), '$.recovery') IS NOT NULL) = json_extract(shape.value, '$.Recovery')
  AND (json_extract(NULLIF(input_json,''), '$.host_signal') IS NOT NULL) = json_extract(shape.value, '$.HostSignal');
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
	facts, encodeErr := json.Marshal(turnkind.Facts())
	return Part{Source: []byte(submissions + turns + releasedAnswerForm + string(facts)), Apply: func(ctx context.Context, tx *sql.Tx) error {
		if encodeErr != nil {
			return encodeErr
		}
		for _, statement := range []string{submissions, turns} {
			if _, err := tx.ExecContext(ctx, statement, string(facts)); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, releasedAnswerForm)
		return err
	}}
}
