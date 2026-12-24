package projectsource

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/pkg/api"
)

// requireNoUnsavedText refuses a move onto unsaved text. The path has no file
// then, so the file system alone would let the move through.
func (s *SourceMutationJournal) requireNoUnsavedText(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, to string) error {
	if s.db == nil {
		return nil
	}
	path, err := db.UnsavedTextAt(ctx, s.db, projectID, branch.String(), rootID, to)
	if err != nil {
		return err
	}
	if path != "" {
		return fmt.Errorf("%w: %s has unsaved text in the editor", ErrSourceExists, path)
	}
	return nil
}

// MoveUnsettled reports whether a move of the path, or of a folder above it,
// changed the disk or may still do so without a settled record.
func (s *SourcePaths) MoveUnsettled(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (bool, error) {
	if s == nil || s.journal.db == nil {
		return false, nil
	}
	rows, err := s.journal.db.QueryContext(ctx, `SELECT plan_json FROM source_mutations WHERE project_id=?
 AND (status IN (?,?) OR status=? AND COALESCE(json_extract(plan_json,'$.hold_started'),0)=1)`,
		projectID, SourceMutationPrepared, SourceMutationFileApplied, SourceMutationFailed)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		var plan sourceMutationPlan
		if err := json.Unmarshal([]byte(raw), &plan); err != nil {
			return false, fmt.Errorf("decode pending source mutation: %w", err)
		}
		for _, in := range plan.ledgerInputs("") {
			if movesAway(in, branch, rootID, path) {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

func movesAway(in sourceledger.RecordInput, branch sourcebranch.ID, rootID, path string) bool {
	fromRoot, from := in.FromRootID, in.FromPath
	if fromRoot == "" {
		fromRoot = in.RootID
	}
	if in.Op == api.SourceChangeOpDelete && in.MovedTo != nil {
		from = in.Path
	}
	return from != "" && in.BranchID == branch && fromRoot == rootID && (path == from || strings.HasPrefix(path, from+"/"))
}
