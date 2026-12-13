package invocation

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/lycaon/lycaon/internal/blobstore"
)

const outputPublicationPageSize = 64

type ProgramOutputPublicationFile struct {
	ID, ProgramID, ExecutionID, Stream, Reference string
	BlobSHA256                                    string
	BlobSize                                      int64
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
	rows, err := r.database.QueryContext(ctx, `
		SELECT o.id, o.program_id, COALESCE(o.execution_id,''), o.stream, o.reference, o.blob_json
		FROM invocation_program_outputs o
		JOIN invocation_programs p ON p.id=o.program_id
		JOIN invocation_receipts i ON i.id=p.parent_receipt_id
		WHERE o.program_id=? AND i.session_id=? AND o.id>? AND o.stream IN ('stdout','stderr')`+publishedProgramOutput+`
		ORDER BY o.id LIMIT ?`, program, session, after, outputPublicationPageSize)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanProgramOutputPublicationFiles(rows)
}

// SessionProgramOutputFiles lists all published command stream views for session.
func (r *SQLRecorder) SessionProgramOutputFiles(ctx context.Context, session, after string) ([]ProgramOutputPublicationFile, error) {
	rows, err := r.database.QueryContext(ctx, `
		SELECT o.id, o.program_id, COALESCE(o.execution_id,''), o.stream, o.reference, o.blob_json
		FROM invocation_program_outputs o
		JOIN invocation_programs p ON p.id=o.program_id
		JOIN invocation_receipts i ON i.id=p.parent_receipt_id
		WHERE i.session_id=? AND o.id>? AND o.stream IN ('stdout','stderr')`+publishedProgramOutput+`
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
	var blobJSON string
	err := r.database.QueryRowContext(ctx, `
		SELECT o.id, o.program_id, COALESCE(o.execution_id,''), o.stream, o.reference, o.blob_json
		FROM invocation_program_outputs o
		JOIN invocation_programs p ON p.id=o.program_id
		JOIN invocation_receipts i ON i.id=p.parent_receipt_id
		WHERE i.session_id=? AND o.program_id=? AND COALESCE(o.execution_id,'')=? AND o.stream=?`+publishedProgramOutput+`
		LIMIT 1`, session, program, execution, stream).Scan(&file.ID, &file.ProgramID, &file.ExecutionID, &file.Stream, &file.Reference, &blobJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return ProgramOutputPublicationFile{}, false, nil
	}
	if err != nil {
		return ProgramOutputPublicationFile{}, false, err
	}
	populateBlobMeta(&file, blobJSON)
	return file, true, nil
}

func scanProgramOutputPublicationFiles(rows *sql.Rows) ([]ProgramOutputPublicationFile, error) {
	var files []ProgramOutputPublicationFile
	for rows.Next() {
		var file ProgramOutputPublicationFile
		var blobJSON string
		if err := rows.Scan(&file.ID, &file.ProgramID, &file.ExecutionID, &file.Stream, &file.Reference, &blobJSON); err != nil {
			return nil, err
		}
		populateBlobMeta(&file, blobJSON)
		files = append(files, file)
	}
	return files, rows.Err()
}

func populateBlobMeta(file *ProgramOutputPublicationFile, blobJSON string) {
	var blob blobstore.Blob
	if err := json.Unmarshal([]byte(blobJSON), &blob); err == nil {
		if len(blob.ID) >= 64 {
			if _, hexErr := hex.DecodeString(blob.ID[:64]); hexErr == nil {
				file.BlobSHA256 = blob.ID[:64]
			}
		}
		file.BlobSize = blob.Size
	}
}
