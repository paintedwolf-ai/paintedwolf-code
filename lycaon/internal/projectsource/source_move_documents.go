package projectsource

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/pkg/api"
)

// UnsavedTextError refuses a move onto unsaved text. The destination has no
// file then, so the file system alone would let the move through.
type UnsavedTextError struct {
	// Path is the first document in the way, Others the number of further ones.
	Path   string
	Others int
}

func (e *UnsavedTextError) Error() string {
	return fmt.Sprintf("%q has no file but holds unsaved text in the editor", e.Path)
}

func (e *UnsavedTextError) Unwrap() error { return ErrSourceExists }

// admitMove runs where the operation holds its paths and nothing has changed
// yet, for the first request and for each repetition.
func (s *SourceMutationService) admitMove(ctx context.Context, row *sourceMutationRow) error {
	records := row.Plan.ledgerInputs(row.ID)
	if err := s.requireSettledPaths(ctx, row.ID, row.ProjectID, records); err != nil {
		return err
	}
	for _, record := range records {
		if err := s.CheckMove(ctx, record, row.Plan.ToAbs); err != nil {
			return err
		}
	}
	return nil
}

// CheckMove refuses a move onto unsaved text. target is the destination on disk.
func (s *SourceMutationService) CheckMove(ctx context.Context, record sourceledger.RecordInput, target string) error {
	if s.Journal.db == nil || record.Op != api.SourceChangeOpRename {
		return nil
	}
	moving := record.FromPath
	if record.FromRootID != "" && record.FromRootID != record.RootID {
		moving = ""
	}
	paths, err := db.UnsavedTextAt(ctx, s.Journal.db, db.EditorPlace{
		ProjectID: record.ProjectID, BranchID: record.BranchID.String(), RootID: record.RootID, Path: record.Path,
	}, confine.FoldsCase(filepath.Dir(target)), moving)
	if err != nil || len(paths) == 0 {
		return err
	}
	return &UnsavedTextError{Path: paths[0], Others: len(paths) - 1}
}

// arrivedAt turns the removal that ends a move into the announcement of it.
func arrivedAt(change sourcefeed.Change, to *sourceledger.MovedTo) sourcefeed.Change {
	if to == nil {
		return change
	}
	change.Op = api.SourceChangeOpRename
	change.FromRootID, change.FromPath, change.FromAbsPath = change.RootID, change.Path, change.AbsPath
	change.RootID, change.Path, change.AbsPath = to.RootID, to.Path, ""
	return change
}
