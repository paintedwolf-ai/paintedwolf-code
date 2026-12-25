package db

import "context"

// UnsavedEditorText is true of a document that carries text its file does not:
// typing, or an agent's edit that waits for a save.
const UnsavedEditorText = `(dirty=1 OR held_agent_version_id<>'')`

// UnsavedEditorDocument names a document whose text no file holds.
type UnsavedEditorDocument struct{ ID, Path string }

// UnsavedEditorDocuments lists a project's documents with unsaved text, of every
// root when rootID is empty.
func UnsavedEditorDocuments(ctx context.Context, database DBTX, projectID, rootID string) ([]UnsavedEditorDocument, error) {
	rows, err := database.QueryContext(ctx, `SELECT id, path FROM editor_documents
 WHERE project_id=? AND (?='' OR root_id=?) AND `+UnsavedEditorText+` ORDER BY path, id`, projectID, rootID, rootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []UnsavedEditorDocument
	for rows.Next() {
		var document UnsavedEditorDocument
		if err := rows.Scan(&document.ID, &document.Path); err != nil {
			return nil, err
		}
		out = append(out, document)
	}
	return out, rows.Err()
}
