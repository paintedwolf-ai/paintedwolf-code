package workspace

import (
	"context"

	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
)

// OverlayWorkspaceDivergencePaths returns workspace divergence paths without a
// baseline: O(changed) from a mounted view's consumer.Engine, and from a
// materialized view's stat manifest.
func OverlayWorkspaceDivergencePaths(ctx context.Context, branchRoot string) ([]string, bool, error) {
	eng, ok := consumer.LookupBranchEngine(branchRoot)
	if !ok || eng == nil {
		return materializedDivergencePaths(ctx, branchRoot)
	}
	paths, err := eng.DivergenceRelativePaths(ctx, "")
	return paths, true, err
}
