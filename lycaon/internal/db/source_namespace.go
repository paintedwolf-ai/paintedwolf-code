package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// EditorDocumentMove names where a file or folder was and where it is now.
type EditorDocumentMove struct {
	ProjectID                      string
	FromBranchID, FromRootID, From string
	ToBranchID, ToRootID, To       string
	At                             time.Time
}

type movingEditorDocument struct{ id, target string }

// MoveEditorDocuments takes the documents at or below a moved entry to its new
// place and returns every document it changed. A document already there gives
// way unless it holds unsaved text; then the arriving one stays, absent.
func MoveEditorDocuments(ctx context.Context, q *Queries, move EditorDocumentMove) ([]string, error) {
	moving, err := editorDocumentsBelow(ctx, q, move)
	if err != nil || len(moving) == 0 {
		return nil, err
	}
	at := move.At.UTC().Format(time.RFC3339Nano)
	var changed []string
	for _, document := range moving {
		occupied, removed, err := vacateEditorDocument(ctx, q, move, document)
		if err != nil {
			return nil, err
		}
		changed = append(append(changed, removed...), document.id)
		if occupied {
			if _, err := q.db.ExecContext(ctx, `UPDATE editor_documents SET absent=1, revision=revision+1, updated_at=? WHERE id=?`, at, document.id); err != nil {
				return nil, err
			}
			continue
		}
		if err := placeEditorDocument(ctx, q, move, document, at); err != nil {
			return nil, err
		}
	}
	return changed, nil
}

// placeEditorDocument writes the new address with the file recorded there.
func placeEditorDocument(ctx context.Context, q *Queries, move EditorDocumentMove, document movingEditorDocument, at string) error {
	head, err := q.GetSourceBranchHeadByPath(ctx, GetSourceBranchHeadByPathParams{
		ProjectID: move.ProjectID, BranchID: move.ToBranchID, RootID: move.ToRootID, Path: document.target,
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = q.db.ExecContext(ctx, `UPDATE editor_documents SET branch_id=?, root_id=?, path=?, file_id=COALESCE(NULLIF(?,''),file_id),
 absent=CASE WHEN ? THEN 0 ELSE absent END, revision=revision+1, updated_at=? WHERE id=?`,
		move.ToBranchID, move.ToRootID, document.target, head.FileID, head.ContentSha256 != "", at, document.id)
	return err
}

func editorDocumentsBelow(ctx context.Context, q *Queries, move EditorDocumentMove) ([]movingEditorDocument, error) {
	rows, err := q.db.QueryContext(ctx, `SELECT id, ? || substr(path, length(?)+1) FROM editor_documents
 WHERE project_id=? AND branch_id=? AND root_id=? AND (path=? OR substr(path, 1, length(?)+1)=? || '/') ORDER BY path`,
		move.To, move.From, move.ProjectID, move.FromBranchID, move.FromRootID, move.From, move.From, move.From)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []movingEditorDocument
	for rows.Next() {
		var document movingEditorDocument
		if err := rows.Scan(&document.id, &document.target); err != nil {
			return nil, err
		}
		out = append(out, document)
	}
	return out, rows.Err()
}

func vacateEditorDocument(ctx context.Context, q *Queries, move EditorDocumentMove, arriving movingEditorDocument) (occupied bool, removed []string, err error) {
	var id string
	err = q.db.QueryRowContext(ctx, `SELECT id, dirty FROM editor_documents WHERE project_id=? AND branch_id=? AND root_id=? AND path=? AND id<>?`,
		move.ProjectID, move.ToBranchID, move.ToRootID, arriving.target, arriving.id).Scan(&id, &occupied)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil || occupied {
		return occupied, nil, err
	}
	for _, statement := range []string{
		`DELETE FROM source_text_contributions WHERE document_id=?`,
		`DELETE FROM editor_documents WHERE id=?`,
	} {
		if _, err := q.db.ExecContext(ctx, statement, id); err != nil {
			return false, nil, err
		}
	}
	return false, []string{id}, nil
}

// UnsavedTextAt names an open document with unsaved text at or below a path,
// or is empty.
func UnsavedTextAt(ctx context.Context, database DBTX, projectID, branchID, rootID, path string) (string, error) {
	var found string
	err := database.QueryRowContext(ctx, `SELECT path FROM editor_documents WHERE project_id=? AND branch_id=? AND root_id=? AND dirty=1
 AND (path=? OR substr(path, 1, length(?)+1)=? || '/') ORDER BY path LIMIT 1`, projectID, branchID, rootID, path, path, path).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return found, err
}

// AdoptOutsideTree moves current addresses into the new root and preserves recorded versions.
func AdoptOutsideTree(ctx context.Context, q *Queries, projectID, rootID, rel string) error {
	outside, err := q.GetProjectOutsideRootID(ctx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	dir, err := q.GetSourceDirectoryRoot(ctx, GetSourceDirectoryRootParams{ProjectID: projectID, BranchID: "", RootID: outside})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, name := range strings.Split(rel, "/") {
		dir, err = q.GetSourceDirectoryChild(ctx, GetSourceDirectoryChildParams{ParentID: NullString(dir.ID), Name: name})
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	subtree, err := queryStringColumn(ctx, q.db, sourceSubtreeQuery, dir.ID)
	if err != nil {
		return err
	}
	for _, id := range subtree {
		if err := q.MoveSourceDirectoryHeadsRoot(ctx, MoveSourceDirectoryHeadsRootParams{RootID: rootID, DirectoryID: id}); err != nil {
			return err
		}
		if err := q.MoveSourceDirectoryRoot(ctx, MoveSourceDirectoryRootParams{RootID: rootID, DirectoryID: id}); err != nil {
			return err
		}
	}
	if err := q.AdoptSourceDirectoryAsRoot(ctx, AdoptSourceDirectoryAsRootParams{DirectoryID: dir.ID, RootID: rootID}); err != nil {
		return err
	}
	return q.MoveOutsideEditorDocuments(ctx, MoveOutsideEditorDocumentsParams{RootID: rootID, Prefix: rel, ProjectID: projectID, OutsideRootID: outside})
}

const sourceSubtreeQuery = `
		WITH RECURSIVE subtree(id) AS (
		    SELECT source_directories.id FROM source_directories WHERE source_directories.id = ?
		    UNION ALL
		    SELECT d.id FROM source_directories d JOIN subtree parent ON d.parent_id = parent.id
		)
		SELECT subtree.id FROM subtree`
