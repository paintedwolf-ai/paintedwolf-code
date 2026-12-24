package projectsource

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcebranch"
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

// CheckMove refuses a move onto unsaved text. root is the folder on disk that
// the record's destination is relative to.
func (s *SourceMutationService) CheckMove(ctx context.Context, record sourceledger.RecordInput, root string) error {
	if s.Journal.db == nil || record.Op != api.SourceChangeOpRename {
		return nil
	}
	moving := record.FromPath
	if record.FromRootID != "" && record.FromRootID != record.RootID {
		moving = ""
	}
	paths, err := db.UnsavedTextAt(ctx, s.Journal.db, db.EditorPlace{
		ProjectID: record.ProjectID, BranchID: record.BranchID.String(), RootID: record.RootID, Path: record.Path, FoldsCase: confine.FoldsCase(root),
	}, moving)
	if err != nil || len(paths) == 0 {
		return err
	}
	return &UnsavedTextError{Path: paths[0], Others: len(paths) - 1}
}

// UnsettledOperation names an operation that moves, removes or restores the
// path, or a folder above it, and has not been recorded. Empty means none.
func (s *SourceMutationService) UnsettledOperation(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (string, error) {
	if s.Journal.db == nil {
		return "", nil
	}
	rows, err := s.Journal.db.QueryContext(ctx, `SELECT id, plan_json FROM source_mutations WHERE project_id=?
 AND (status IN (?,?) OR status=? AND COALESCE(json_extract(plan_json,'$.hold_started'),0)=1) ORDER BY created_at, id`,
		projectID, SourceMutationPrepared, SourceMutationFileApplied, SourceMutationFailed)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return "", err
		}
		var plan sourceMutationPlan
		if err := json.Unmarshal([]byte(raw), &plan); err != nil {
			return "", fmt.Errorf("decode source mutation %s: %w", id, err)
		}
		if plan.movesEntry(branch, rootID, path) {
			return id, nil
		}
	}
	return "", rows.Err()
}

// movesEntry reports whether the operation takes the path away from its place
// or brings it there.
func (p *sourceMutationPlan) movesEntry(branch sourcebranch.ID, rootID, path string) bool {
	within := func(b sourcebranch.ID, root, entry string) bool {
		return b == branch && root == rootID && entry != "" && (path == entry || strings.HasPrefix(path, entry+"/"))
	}
	for _, in := range p.ledgerInputs("") {
		switch {
		case in.Op == api.SourceChangeOpRename:
			from := in.FromRootID
			if from == "" {
				from = in.RootID
			}
			if within(in.BranchID, from, in.FromPath) || within(in.BranchID, in.RootID, in.Path) {
				return true
			}
		case in.Op == api.SourceChangeOpDelete || p.Kind == sourcePlanRestore:
			if within(in.BranchID, in.RootID, in.Path) || in.MovedTo != nil && within(in.MovedTo.BranchID, in.MovedTo.RootID, in.MovedTo.Path) {
				return true
			}
		}
	}
	return false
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
