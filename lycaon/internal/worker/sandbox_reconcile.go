package worker

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReferencedBranchNames supplies both sweeps, including their under-lock recheck.
// Jobs store installation-relative paths and lanes record their physical roots.
func (b *BranchService) ReferencedBranchNames(ctx context.Context) (map[string]struct{}, error) {
	terminal, err := db.MarshalJSON(api.WorkerStatusTerminalValues())
	if err != nil {
		return nil, err
	}
	refs, err := b.store.queries.ListReferencedWorkerBranches(ctx, terminal.String)
	if err != nil {
		return nil, err
	}
	names := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		names[branchName(ref)] = struct{}{}
	}
	return names, nil
}
