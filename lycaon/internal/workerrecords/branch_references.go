package workerrecords

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"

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

// WorkerFolders records which worker folders are held and which are free to remove.
type WorkerFolders struct{ q *db.Queries }

// ReleasedFolders returns which of the named worker folders this store held and
// nothing in it holds any longer. It supplies both sweeps and their under-lock
// recheck. A folder the store knows nothing of is not among them.
func (f *WorkerFolders) ReleasedFolders(ctx context.Context, names []string) (map[string]struct{}, error) {
	recorded, err := f.q.ReleasedFiles(ctx, db.ReleasedWorkerFolder)
	if err != nil {
		return nil, err
	}
	known := make(map[string]struct{}, len(recorded))
	for _, folder := range recorded {
		known[filepath.Base(folder)] = struct{}{}
	}
	ids, err := json.Marshal(names)
	if err != nil {
		return nil, err
	}
	// A job that ended before it had a folder can have left the one named by its id.
	jobs, err := f.q.ListExistingWorkerJobIDs(ctx, string(ids))
	if err != nil {
		return nil, err
	}
	for _, id := range jobs {
		known[id] = struct{}{}
	}
	held, err := f.ReferencedBranchNames(ctx)
	if err != nil {
		return nil, err
	}
	released := make(map[string]struct{})
	for _, name := range names {
		_, isKnown := known[name]
		if _, isHeld := held[name]; isKnown && !isHeld {
			released[name] = struct{}{}
		}
	}
	return released, nil
}

// ReserveFolder records a folder before it is made. Until a worker holds it, a
// crash leaves it to the sweeps.
func (f *WorkerFolders) ReserveFolder(ctx context.Context, name string) error {
	return f.q.ReleaseFiles(ctx, db.ReleasedWorkerFolder, name)
}

// ForgetMissingFolders drops the records of released folders that onDisk, which
// runs after the records are read, no longer finds.
func (f *WorkerFolders) ForgetMissingFolders(ctx context.Context, onDisk func() (map[string]struct{}, error)) error {
	recorded, err := f.q.ReleasedFiles(ctx, db.ReleasedWorkerFolder)
	if err != nil || len(recorded) == 0 {
		return err
	}
	names, err := onDisk()
	if err != nil {
		return err
	}
	gone := slices.DeleteFunc(recorded, func(folder string) bool {
		_, present := names[filepath.Base(folder)]
		return present
	})
	return f.q.ForgetReleased(ctx, db.ReleasedWorkerFolder, gone)
}

// ReferencedBranchNames names the folders that a job or a lane holds.
func (f *WorkerFolders) ReferencedBranchNames(ctx context.Context) (map[string]struct{}, error) {
	refs, err := BranchReferences(ctx, f.q)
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
