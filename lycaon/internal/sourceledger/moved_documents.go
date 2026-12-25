package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

// movedDocuments collects the moves that one transaction records and takes the
// editor documents along when all of them are known.
type movedDocuments struct {
	waiting   []db.EditorDocumentMove
	documents []db.MovedEditorDocument
	ctx       func() context.Context
	// first is the ordinal of the step's first record.
	first int64
}

// OnDocumentsMoved reports what a committed recording did to the editor
// documents. The receiver can be inside a rewind, which holds every document.
func (s *Store) OnDocumentsMoved(fn func(context.Context, []db.MovedEditorDocument)) {
	s.documentsMoved.Store(&fn)
}

// follow notes the move of an entry whose record puts it at another place. A
// file recorded away from its last place moved, whatever the operation. One
// whose record already holds the place did not.
func (d *movedDocuments) follow(in RecordInput, fileID string, prior *db.SourceBranchHeads, ordinal int64) {
	if d.first == 0 {
		d.first = ordinal
	}
	here := db.EditorPlace{ProjectID: in.ProjectID, BranchID: in.BranchID.String(), RootID: in.RootID, Path: in.Path}
	move := db.EditorDocumentMove{FileID: fileID, From: here, To: here, At: in.TS}
	if prior != nil {
		move.Gone = api.SourceVersionState(prior.State) == api.SourceVersionStateAbsent && prior.Ordinal < d.first
	}
	switch {
	case in.Op == api.SourceChangeOpDelete:
		if in.MovedTo == nil {
			return
		}
		move.To.BranchID, move.To.RootID, move.To.Path = in.MovedTo.BranchID.String(), in.MovedTo.RootID, in.MovedTo.Path
	case in.Op == api.SourceChangeOpRename && in.FromPath != "":
		move.From.RootID, move.From.Path = in.FromRootID, in.FromPath
	case prior != nil:
		move.From.RootID, move.From.Path = prior.RootID, prior.Path
	default:
		return
	}
	if move.From.RootID == "" {
		move.From.RootID = in.RootID
	}
	if move.From != move.To {
		d.waiting = append(d.waiting, move)
	}
}

// settle moves the documents of every move the transaction has recorded.
func (d *movedDocuments) settle(ctx context.Context, q *db.Queries) error {
	moves := d.waiting
	d.waiting = nil
	if len(moves) == 0 {
		return nil
	}
	documents, err := db.MoveEditorDocuments(ctx, q, moves, func(place db.EditorPlace) (bool, error) {
		abs, err := EntryPath(ctx, q, place.ProjectID, place.RootID, place.Path)
		return err == nil && confine.FoldsCase(filepath.Dir(abs)), err
	})
	if err != nil || len(documents) == 0 {
		return err
	}
	d.documents = append(d.documents, documents...)
	d.ctx = func() context.Context { return context.WithoutCancel(ctx) }
	return nil
}

// EntryPath is the host path of an entry in one of the project's folders or
// outside all of them.
func EntryPath(ctx context.Context, q *db.Queries, projectID, rootID, rel string) (string, error) {
	outside, err := q.GetProjectOutsideRootID(ctx, projectID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err == nil && outside == rootID {
		return projectroot.OutsideAbs(rel), nil
	}
	root, err := q.GetProjectRootByID(ctx, db.GetProjectRootByIDParams{ID: rootID, ProjectID: projectID})
	if err != nil {
		return "", err
	}
	return filepath.Join(root.Path, filepath.FromSlash(rel)), nil
}

// publish reports the moves that the database holds, so a transaction that
// was rolled back reports none.
func (d movedDocuments) publish(s *Store) {
	if len(d.documents) == 0 {
		return
	}
	d.publishWith(d.ctx(), s)
}

func (d movedDocuments) publishWith(ctx context.Context, s *Store) {
	fn := s.documentsMoved.Load()
	if len(d.documents) == 0 || fn == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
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
