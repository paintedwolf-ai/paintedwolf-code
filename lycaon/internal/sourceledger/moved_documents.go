package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// movedDocuments collects what one recording did to the editor documents.
type movedDocuments struct {
	documents []db.MovedEditorDocument
	ctx       func() context.Context
}

// OnDocumentsMoved reports what a committed recording did to the editor
// documents. The receiver can be inside a rewind, which holds every document.
func (s *Store) OnDocumentsMoved(fn func(context.Context, []db.MovedEditorDocument)) {
	s.documentsMoved.Store(&fn)
}

// follow moves the documents of an entry whose record puts it at another
// place. A file recorded away from its last place moved, whatever the operation.
func (d *movedDocuments) follow(ctx context.Context, q *db.Queries, in RecordInput, prior *db.SourceBranchHeads) error {
	here := db.EditorPlace{ProjectID: in.ProjectID, BranchID: in.BranchID.String(), RootID: in.RootID, Path: in.Path}
	move := db.EditorDocumentMove{From: here, To: here, At: in.TS}
	switch {
	case in.Op == api.SourceChangeOpDelete:
		if in.MovedTo == nil {
			return nil
		}
		move.To.BranchID, move.To.RootID, move.To.Path = in.MovedTo.BranchID.String(), in.MovedTo.RootID, in.MovedTo.Path
	case in.Op == api.SourceChangeOpRename && in.FromPath != "":
		move.From.RootID, move.From.Path = in.FromRootID, in.FromPath
	case prior != nil && (prior.RootID != in.RootID || prior.Path != in.Path):
		move.From.RootID, move.From.Path = prior.RootID, prior.Path
	default:
		return nil
	}
	if move.From.RootID == "" {
		move.From.RootID = in.RootID
	}
	root, err := q.GetProjectRootByID(ctx, db.GetProjectRootByIDParams{ID: move.To.RootID, ProjectID: in.ProjectID})
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	} else {
		move.To.FoldsCase = confine.FoldsCase(root.Path)
	}
	documents, err := db.MoveEditorDocuments(ctx, q, move)
	if err != nil || d == nil || len(documents) == 0 {
		return err
	}
	d.documents = append(d.documents, documents...)
	d.ctx = func() context.Context { return context.WithoutCancel(ctx) }
	return nil
}

// publish reports the moves that the database holds, so a transaction that
// was rolled back reports none.
//
//nolint:contextcheck,nolintlint // A committed move is reported although its caller is gone.
func (d movedDocuments) publish(s *Store) {
	fn := s.documentsMoved.Load()
	if len(d.documents) == 0 || fn == nil {
		return
	}
	ctx := d.ctx()
	var kept []db.MovedEditorDocument
	for _, moved := range d.documents {
		held, err := s.holdsMove(ctx, moved)
		if err != nil {
			slog.WarnContext(ctx, "read moved editor document", "document_id", moved.ID, "err", err)
		}
		if held {
			kept = append(kept, moved)
		}
	}
	if len(kept) > 0 {
		(*fn)(ctx, kept)
	}
}

func (s *Store) holdsMove(ctx context.Context, moved db.MovedEditorDocument) (bool, error) {
	var branch, root, path string
	var revision int64
	err := s.sqlDB.QueryRowContext(ctx, `SELECT branch_id, root_id, path, revision FROM editor_documents WHERE id=?`, moved.ID).Scan(&branch, &root, &path, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return moved.Outcome == db.EditorDocumentGaveWay, nil
	}
	if err != nil || moved.Outcome == db.EditorDocumentGaveWay {
		return false, err
	}
	return revision >= moved.Revision && branch == moved.Place.BranchID && root == moved.Place.RootID && path == moved.Place.Path, nil
}
