package db

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"strings"
	"time"
)

//go:embed move_unfinished_saves.sql
var moveUnfinishedSavesSQL string

//go:embed unfinished_save_at.sql
var unfinishedSaveAtSQL string

// EditorPlace addresses a file or folder that open documents may belong to.
type EditorPlace struct {
	ProjectID, BranchID, RootID, Path string
	// FoldsCase is set where the folder treats names that differ only in letter
	// case as one name.
	FoldsCase bool
}

// EditorDocumentMove names where a file or folder was and where it is now.
type EditorDocumentMove struct {
	From, To EditorPlace
	At       time.Time
}

// MovedEditorDocument is what a recorded move did to one open document.
type MovedEditorDocument struct {
	ID string
	// Revision is the document's revision after the move.
	Revision int64
	Outcome  EditorMoveOutcome
	// Place is the document's address after the move.
	Place EditorPlace
}

// EditorMoveOutcome tells the documents of a recorded move apart.
type EditorMoveOutcome int

const (
	// EditorDocumentFollowed marks a document that is at its file's new place.
	EditorDocumentFollowed EditorMoveOutcome = iota
	// EditorDocumentStayed marks a document that kept its place because unsaved
	// text holds the new one.
	EditorDocumentStayed
	// EditorDocumentGaveWay marks a document without unsaved text that ended
	// because another file took its place.
	EditorDocumentGaveWay
)

type placedEditorDocument struct {
	id, path string
	// below is the path relative to the place asked for.
	below    string
	unsaved  bool
	revision int64
}

// MoveEditorDocuments takes the documents at or below a moved entry to its new
// place. A document already there gives way unless it holds unsaved text; then
// the arriving one stays, absent. Every record of a move calls it in the
// transaction that writes the record.
func MoveEditorDocuments(ctx context.Context, q *Queries, move EditorDocumentMove) ([]MovedEditorDocument, error) {
	from := move.From
	from.FoldsCase = false
	moving, err := editorDocumentsAt(ctx, q.db, from)
	if err != nil {
		return nil, err
	}
	at := move.At.UTC().Format(time.RFC3339Nano)
	var out []MovedEditorDocument
	for _, document := range moving {
		target := move.To
		if document.below != "" {
			target.Path += "/" + document.below
		}
		occupied, removed, err := vacateEditorPlace(ctx, q, target, document.id)
		if err != nil {
			return nil, err
		}
		out = append(out, removed...)
		moved := MovedEditorDocument{ID: document.id, Revision: document.revision + 1, Outcome: EditorDocumentFollowed, Place: target}
		if occupied {
			moved.Outcome, moved.Place = EditorDocumentStayed, from
			moved.Place.Path = document.path
			_, err = q.db.ExecContext(ctx, `UPDATE editor_documents SET absent=1, revision=revision+1, updated_at=? WHERE id=?`, at, document.id)
		} else {
			err = placeEditorDocument(ctx, q, target, document.id, at)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, moved)
	}
	return out, nil
}

// UnfinishedSaveAt reports a save that is about to write, or has written, the
// file at a place and is not recorded yet.
func UnfinishedSaveAt(ctx context.Context, database DBTX, place EditorPlace) (bool, error) {
	var unfinished bool
	err := database.QueryRowContext(ctx, unfinishedSaveAtSQL, place.ProjectID, place.BranchID, place.RootID, place.Path).Scan(&unfinished)
	return unfinished, err
}

// UnsavedTextAt names the open documents with unsaved text at or below a path,
// except those at or below moving, which are about to leave their own place.
func UnsavedTextAt(ctx context.Context, database DBTX, place EditorPlace, moving string) ([]string, error) {
	documents, err := editorDocumentsAt(ctx, database, place)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, document := range documents {
		if _, leaves := belowEditorPath(document.path, moving, false); document.unsaved && !leaves {
			out = append(out, document.path)
		}
	}
	return out, nil
}

// EditorDocumentPathsAt lists the paths of the open documents at or below a place.
func EditorDocumentPathsAt(ctx context.Context, database DBTX, place EditorPlace) ([]string, error) {
	documents, err := editorDocumentsAt(ctx, database, place)
	var out []string
	for _, document := range documents {
		out = append(out, document.path)
	}
	return out, err
}

// editorDocumentsAt lists the documents at or below a place, in order of path.
func editorDocumentsAt(ctx context.Context, database DBTX, place EditorPlace) ([]placedEditorDocument, error) {
	rows, err := database.QueryContext(ctx, `SELECT id, path, revision, (`+UnsavedEditorText+` OR diverged=1) FROM editor_documents
 WHERE project_id=? AND branch_id=? AND root_id=? ORDER BY path`, place.ProjectID, place.BranchID, place.RootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []placedEditorDocument
	for rows.Next() {
		var document placedEditorDocument
		if err := rows.Scan(&document.id, &document.path, &document.revision, &document.unsaved); err != nil {
			return nil, err
		}
		below, inside := belowEditorPath(document.path, place.Path, place.FoldsCase)
		if !inside {
			continue
		}
		document.below = below
		out = append(out, document)
	}
	return out, rows.Err()
}

// belowEditorPath returns what follows folder in path, empty for folder itself.
func belowEditorPath(path, folder string, foldsCase bool) (string, bool) {
	if folder == "" {
		return "", false
	}
	names, above := strings.Split(path, "/"), strings.Split(folder, "/")
	if len(names) < len(above) {
		return "", false
	}
	for i, name := range above {
		if names[i] != name && !(foldsCase && strings.EqualFold(names[i], name)) {
			return "", false
		}
	}
	return strings.Join(names[len(above):], "/"), true
}

// vacateEditorPlace ends the document of a file that another file replaces. It
// reports a place that unsaved text still holds.
func vacateEditorPlace(ctx context.Context, q *Queries, place EditorPlace, arriving string) (occupied bool, removed []MovedEditorDocument, err error) {
	documents, err := editorDocumentsAt(ctx, q.db, place)
	if err != nil {
		return false, nil, err
	}
	for _, document := range documents {
		if document.below != "" || document.id == arriving {
			continue
		}
		if document.unsaved {
			return true, nil, nil
		}
		for _, statement := range []string{
			`DELETE FROM source_text_contributions WHERE document_id=?`,
			`DELETE FROM editor_documents WHERE id=?`,
		} {
			if _, err := q.db.ExecContext(ctx, statement, document.id); err != nil {
				return false, nil, err
			}
		}
		at := place
		at.Path = document.path
		removed = append(removed, MovedEditorDocument{ID: document.id, Revision: document.revision, Outcome: EditorDocumentGaveWay, Place: at})
	}
	return false, removed, nil
}

// placeEditorDocument writes the new address, with the file recorded there, to
// the document and to its unfinished saves.
func placeEditorDocument(ctx context.Context, q *Queries, place EditorPlace, id, at string) error {
	head, err := q.GetSourceBranchHeadByPath(ctx, GetSourceBranchHeadByPathParams{
		ProjectID: place.ProjectID, BranchID: place.BranchID, RootID: place.RootID, Path: place.Path,
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := q.db.ExecContext(ctx, `UPDATE editor_documents SET branch_id=?, root_id=?, path=?, file_id=COALESCE(NULLIF(?,''),file_id),
 absent=CASE WHEN ? THEN 0 ELSE absent END, revision=revision+1, updated_at=? WHERE id=?`,
		place.BranchID, place.RootID, place.Path, head.FileID, head.ContentSha256 != "", at, id); err != nil {
		return err
	}
	_, err = q.db.ExecContext(ctx, moveUnfinishedSavesSQL, id)
	return err
}
