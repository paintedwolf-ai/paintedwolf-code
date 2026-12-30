package workerrecords

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// BranchReferences reads job and lane references in the same snapshot. Retired
// preparations still hold their folder until its release has been verified.
func BranchReferences(ctx context.Context, q *db.Queries) ([]db.ListReferencedWorkerBranchesRow, error) {
	terminal, err := db.MarshalJSON(api.WorkerStatusTerminalValues())
	if err != nil {
		return nil, err
	}
	return q.ListReferencedWorkerBranches(ctx, terminal.String)
}

// ReferencedBranchNames supplies both sweeps and their under-lock recheck.
func (s *Store) ReferencedBranchNames(ctx context.Context) (map[string]struct{}, error) {
	refs, err := BranchReferences(ctx, s.q)
	if err != nil {
		return nil, err
	}
	names := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		names[filepath.Base(ref.Folder)] = struct{}{}
	}
	return names, nil
}

// ReleaseBranchReference reports whether this was the last holder, inside
// the same write transaction that releases the job or retired preparation.
func ReleaseBranchReference(ctx context.Context, q *db.Queries, ref db.ListReferencedWorkerBranchesRow, jobID string) (bool, error) {
	switch {
	case jobID != "" && ref.LaneWorker == "":
		if err := CheckBranchRelease(ctx, q, jobID); err != nil {
			return false, err
		}
		if err := q.ClearWorkerJobWorkspaceRoot(ctx, jobID); err != nil {
			return false, err
		}
	case jobID == "" && ref.LaneWorker != "" && ref.Retired != 0:
		n, err := q.ReleaseWorkerPreparationFolder(ctx, db.ReleaseWorkerPreparationFolderParams{
			WorkerID: ref.LaneWorker, Generation: ref.Generation, PreparationRef: ref.Folder,
		})
		if err != nil {
			return false, err
		}
		if n != 1 {
			return false, fmt.Errorf("worker preparation changed before release")
		}
	default:
		return false, fmt.Errorf("invalid branch reference for release")
	}
	refs, err := BranchReferences(ctx, q)
	if err != nil {
		return false, err
	}
	for _, other := range refs {
		if filepath.Base(other.Folder) == filepath.Base(ref.Folder) {
			return false, nil
		}
	}
	return true, nil
}
