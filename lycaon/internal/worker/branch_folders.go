package worker

import (
	"context"

	"github.com/lycaon/lycaon/internal/workspace"
)

// branchFolder is the name of the folder a job runs in: the one its recorded root names, or, while
// none is recorded, the one that is prepared under the job's id.
func branchFolder(jobID, root string) string {
	if name := workspace.BranchName(root); name != "" {
		return name
	}
	return jobID
}

// BranchFolders pairs each branch folder's name with the jobs that ran in it, in the order they were
// created. Recovery, retention and removal find a folder's jobs here and nowhere else: a lane keeps
// one folder across its worker's rounds, so a folder's name need not be a job's id.
func (b *BranchService) BranchFolders(ctx context.Context) (map[string][]BranchJob, error) {
	jobs, err := b.ListBranchJobs(ctx)
	if err != nil {
		return nil, err
	}
	folders := make(map[string][]BranchJob, len(jobs))
	for _, job := range jobs {
		folders[job.Branch] = append(folders[job.Branch], job)
	}
	return folders, nil
}

// SealedBranches names the folders whose trees retention may reclaim: every job that ran there is
// sealed, and no open worker goes on in it.
func (b *BranchService) SealedBranches(ctx context.Context) (map[string]bool, error) {
	folders, err := b.BranchFolders(ctx)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	lanes := b.lanes
	b.mu.Unlock()
	inUse := make(map[string]struct{})
	if lanes != nil && lanes.Records != nil {
		if err := RetainLanes(ctx, inUse, lanes.Records.OpenLaneRoots); err != nil {
			return nil, err
		}
	}
	sealed := make(map[string]bool, len(folders))
	for name, jobs := range folders {
		_, open := inUse[name]
		sealed[name] = !open && allSealed(jobs)
	}
	return sealed, nil
}

func allSealed(jobs []BranchJob) bool {
	for _, job := range jobs {
		if !job.Sealed {
			return false
		}
	}
	return true
}
