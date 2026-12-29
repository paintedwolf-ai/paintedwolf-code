package sourceapi

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/sandbox"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// appendLayeredWorkerDivergenceChanges augments worker job change listings with O(changed)
// divergence entries from a registered layered consumer.Engine.
func appendLayeredWorkerDivergenceChanges(
	ctx context.Context,
	branchRoot string,
	checkpointID string,
	files []wire.WorkerJobChangedFile,
) []wire.WorkerJobChangedFile {
	if strings.TrimSpace(branchRoot) == "" {
		return files
	}
	eng, ok := consumer.LookupBranchEngine(branchRoot)
	if !ok || eng == nil {
		return files
	}
	sum, err := eng.ComputeDivergence(ctx, strings.TrimSpace(checkpointID))
	if err != nil || !sum.HasDivergence {
		return files
	}
	seen := make(map[layeredfs.QualifiedPath]bool, len(files))
	for _, f := range files {
		seen[layeredfs.QualifiedPath{RootID: f.RootID, Rel: f.Path}] = true
	}
	for _, entry := range sum.Entries {
		if seen[entry.Path] || sandbox.OmitWorkerPath(entry.Path.Rel) {
			continue
		}
		seen[entry.Path] = true
		op := "modify"
		switch entry.Kind {
		case consumer.DivergenceAdded:
			op = "create"
		case consumer.DivergenceDeleted:
			op = "delete"
		case consumer.DivergenceRenamed:
			op = "move"
		default:
		}
		files = append(files, wire.WorkerJobChangedFile{
			RootID: entry.Path.RootID,
			Path:   entry.Path.Rel,
			Op:     wire.SourceChangeOp(op),
		})
	}
	return files
}
