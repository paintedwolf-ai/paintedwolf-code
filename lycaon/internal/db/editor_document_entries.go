package db

import (
	"context"
	"database/sql"
	"errors"
)

// EditorDocumentEntry is an open document's address and the file system entry
// last seen there.
type EditorDocumentEntry struct {
	ID, BranchID, RootID, Path, FileID, EntryIdentity string
}

// EditorDocumentEntries lists the project's documents with their entries.
func EditorDocumentEntries(ctx context.Context, database DBTX, projectID string) ([]EditorDocumentEntry, error) {
	rows, err := database.QueryContext(ctx, `SELECT id, branch_id, root_id, path, file_id, entry_identity
 FROM editor_documents WHERE project_id=? ORDER BY id`, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []EditorDocumentEntry
	for rows.Next() {
		var d EditorDocumentEntry
		if err := rows.Scan(&d.ID, &d.BranchID, &d.RootID, &d.Path, &d.FileID, &d.EntryIdentity); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SetEditorDocumentEntry records the entry seen at a document's address. The
// document's revision stays, since its text does.
func SetEditorDocumentEntry(ctx context.Context, database DBTX, d EditorDocumentEntry) error {
	_, err := database.ExecContext(ctx, `UPDATE editor_documents SET entry_identity=?
 WHERE id=? AND root_id=? AND path=? AND entry_identity<>?`, d.EntryIdentity, d.ID, d.RootID, d.Path, d.EntryIdentity)
	return err
}

// OutsideMoveOrigin returns the place that a recorded file left when something
// outside the host moved it, if that move is the last thing recorded of it.
func OutsideMoveOrigin(ctx context.Context, database DBTX, file SourceBranchHeads) (EditorPlace, bool, error) {
	origin := EditorPlace{ProjectID: file.ProjectID, BranchID: file.BranchID}
	err := database.QueryRowContext(ctx, `SELECT e.from_root_id, e.from_path
 FROM source_effects e JOIN source_operations o ON o.id=e.operation_id
 WHERE e.project_id=? AND e.ordinal=? AND e.file_id=? AND e.op='rename' AND e.from_path<>'' AND o.origin='external'`,
		file.ProjectID, file.Ordinal, file.FileID).Scan(&origin.RootID, &origin.Path)
	if errors.Is(err, sql.ErrNoRows) {
		return EditorPlace{}, false, nil
	}
	return origin, err == nil, err
}
