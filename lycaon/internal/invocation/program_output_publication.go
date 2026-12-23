package invocation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	_ "embed"
	"github.com/lycaon/lycaon/internal/blobstore"
)

const outputPublicationPageSize = 64

type ProgramOutputPublicationFile struct {
	ID, ProgramID, ExecutionID, Stream, Reference string
	blobJSON                                      string
}

// Blob is the stored copy the row names. An unreadable row is an error, never
// a file without a copy.
func (f ProgramOutputPublicationFile) Blob() (blobstore.Blob, error) {
	var blob blobstore.Blob
	if err := json.Unmarshal([]byte(f.blobJSON), &blob); err != nil {
		return blobstore.Blob{}, fmt.Errorf("program output %s: read its stored copy: %w", f.ID, err)
	}
	return blob, nil
}

func (r *SQLRecorder) ProgramPublicationPending(ctx context.Context, session, program string) (bool, error) {
	var pending bool
	err := r.database.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM invocation_program_publications WHERE program_id=? AND session_id=? AND materialized=0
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
	return scanProgramOutputPublicationFiles(rows)
}

// SessionProgramOutputFiles lists all published command stream views for session.
func (r *SQLRecorder) SessionProgramOutputFiles(ctx context.Context, session, after string) ([]ProgramOutputPublicationFile, error) {
	rows, err := r.database.QueryContext(ctx, sessionOutputFilesSQL+publishedProgramOutput+`
		ORDER BY o.id LIMIT ?`, session, after, outputPublicationPageSize)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanProgramOutputPublicationFiles(rows)
}

// LookupProgramOutputFile resolves one published command stream view bound to session.
func (r *SQLRecorder) LookupProgramOutputFile(ctx context.Context, session, program, execution, stream string) (ProgramOutputPublicationFile, bool, error) {
	var file ProgramOutputPublicationFile
	err := r.database.QueryRowContext(ctx, `
		SELECT o.id, o.program_id, COALESCE(o.execution_id,''), o.stream, o.reference, o.blob_json
		FROM invocation_program_outputs o
		JOIN invocation_programs p ON p.id=o.program_id
		JOIN invocation_receipts i ON i.id=p.parent_receipt_id
		WHERE i.session_id=? AND o.program_id=? AND COALESCE(o.execution_id,'')=? AND o.stream=?`+publishedProgramOutput+`
		LIMIT 1`, session, program, execution, stream).Scan(&file.ID, &file.ProgramID, &file.ExecutionID, &file.Stream, &file.Reference, &file.blobJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return ProgramOutputPublicationFile{}, false, nil
	}
	if err != nil {
		return ProgramOutputPublicationFile{}, false, err
	}
	return file, true, nil
}

func scanProgramOutputPublicationFiles(rows *sql.Rows) ([]ProgramOutputPublicationFile, error) {
	var files []ProgramOutputPublicationFile
	for rows.Next() {
		var file ProgramOutputPublicationFile
		if err := rows.Scan(&file.ID, &file.ProgramID, &file.ExecutionID, &file.Stream, &file.Reference, &file.blobJSON); err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, rows.Err()
}

//go:embed output_publication_files.sql
var outputPublicationFilesSQL string

//go:embed session_output_files.sql
var sessionOutputFilesSQL string
