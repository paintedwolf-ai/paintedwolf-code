package store

import (
	"context"
	"database/sql"
)

type journalRow struct {
	id, project, input string
}

// ScreenRecoveryInputs revisits inputs admitted before the current screening evidence existed.
func (tr *sqlTranscript) ScreenRecoveryInputs(ctx context.Context, session string) error {
	// An admission screened against the previous evidence must commit before the
	// scan. Subsequent writes screen against the newly published evidence.
	tr.core.journalWriters.Lock()
	tr.core.journalWriters.Unlock()
	for _, journal := range []struct{ kind, list, replace string }{
		{
			"submission",
			`SELECT id, project_id, input_json FROM prompt_submissions
			  WHERE session_id = ? AND id > ? AND json_type(nullif(input_json,'')) = 'object' ORDER BY id LIMIT 64`,
			`UPDATE prompt_submissions SET input_json = ? WHERE id = ? AND session_id = ? AND input_json = ?`,
		},
		{
			"turn",
			`SELECT id, project_id, input_json FROM turns
			  WHERE session_id = ? AND id > ? AND json_type(nullif(input_json,'')) = 'object' ORDER BY id LIMIT 64`,
			`UPDATE turns SET input_json = ? WHERE id = ? AND session_id = ? AND input_json = ?`,
		},
	} {
		cursor := ""
		for {
			rows, err := tr.core.db.QueryContext(ctx, journal.list, session, cursor)
			if err != nil {
				return err
			}
			page, err := readJournalPage(rows)
			if err != nil {
				return err
			}
			for _, row := range page {
				protected, err := tr.core.protectJournal(ctx, journal.kind, row.id, row.project, session, row.input)
				if err != nil {
					return err
				}
				if protected != row.input {
					if _, err := tr.core.db.ExecContext(ctx, journal.replace, protected, row.id, session, row.input); err != nil {
						return err
					}
				}
				cursor = row.id
			}
			if len(page) < 64 {
				break
			}
		}
	}
	return nil
}

func readJournalPage(rows *sql.Rows) ([]journalRow, error) {
	defer rows.Close()
	var page []journalRow
	for rows.Next() {
		var row journalRow
		if err := rows.Scan(&row.id, &row.project, &row.input); err != nil {
			return nil, err
		}
		page = append(page, row)
	}
	return page, rows.Err()
}
