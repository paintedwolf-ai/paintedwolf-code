package invocation

import (
	"context"
	_ "embed"
)

const outputPublicationPageSize = 64

type ProgramOutputPublicationFile struct {
	ID, ExecutionID, Stream, Reference string
}

func (r *SQLRecorder) ProgramPublicationPending(ctx context.Context, session, program string) (bool, error) {
	var pending bool
	err := r.database.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM invocation_program_publications
		WHERE program_id=? AND session_id=? AND materialized=0 AND damaged_error=''
		  AND state IN (
			-- codegen:ProgramPublicationState.unfinished:start
			'preparing', 'staged', 'committed'
			-- codegen:ProgramPublicationState.unfinished:end
		  )
	)`, program, session).Scan(&pending)
	return pending, err
}

// ProgramOutputPublicationFiles reads scoped file copies from committed output.
func (r *SQLRecorder) ProgramOutputPublicationFiles(ctx context.Context, session, program, after string) ([]ProgramOutputPublicationFile, error) {
	rows, err := r.database.QueryContext(ctx, outputPublicationFilesSQL+publishedProgramOutput+`
		ORDER BY o.id LIMIT ?`, program, session, after, outputPublicationPageSize)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var files []ProgramOutputPublicationFile
	for rows.Next() {
		var file ProgramOutputPublicationFile
		if err := rows.Scan(&file.ID, &file.ExecutionID, &file.Stream, &file.Reference); err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, rows.Err()
}

// ListReleasingOutputSessions returns every session with kept output marked for
// release, whether or not the session has an unfinished publication.
func (r *SQLRecorder) ListReleasingOutputSessions(ctx context.Context) ([]string, error) {
	rows, err := r.database.QueryContext(ctx, `SELECT DISTINCT i.session_id
		FROM invocation_program_outputs o
		JOIN invocation_programs p ON p.id = o.program_id
		JOIN invocation_receipts i ON i.id = p.parent_receipt_id
		WHERE o.state = 'releasing'
		ORDER BY i.session_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var sessions []string
	for rows.Next() {
		var sessionID string
		if err := rows.Scan(&sessionID); err != nil {
			return nil, err
		}
		sessions = append(sessions, sessionID)
	}
	return sessions, rows.Err()
}

//go:embed output_publication_files.sql
var outputPublicationFilesSQL string
