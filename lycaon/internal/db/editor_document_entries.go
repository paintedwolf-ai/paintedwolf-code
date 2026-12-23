package db

import "context"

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
