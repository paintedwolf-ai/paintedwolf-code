package tools

import (
	"context"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
)

// BranchWorkspace validates and prepares a complete worker branch.
type BranchWorkspace interface {
	ValidateMeta(ctx context.Context) error
	EnsureParents(ctx context.Context, branchRel string) error
}

// RequireBranchWorkspace validates worker-branch context wiring.
func RequireBranchWorkspace(tctx ToolContext) error {
	if strings.TrimSpace(tctx.Source.WorkerBranchRoot) == "" {
		return nil
	}
	if tctx.Source.BranchWorkspace == nil {
		return fmt.Errorf("worker branch workspace not configured: %w", fs.ErrInvalid)
	}
	return nil
}

// ValidateWorkerBranch checks branch metadata before process execution.
func ValidateWorkerBranch(ctx context.Context, tctx ToolContext) error {
	if err := RequireBranchWorkspace(tctx); err != nil {
		return err
	}
	if strings.TrimSpace(tctx.Source.WorkerBranchRoot) == "" {
		return nil
	}
	return tctx.Source.BranchWorkspace.ValidateMeta(ctx)
}

// EnsureWorkerParents creates private directories only at the write itself.
// Session files outside the branch use their own filesystem policy.
func (tc ToolContext) EnsureWorkerParents(ctx context.Context, abs string) error {
	branch := tc.Source.WorkerBranchRoot
	if branch == "" {
		return nil
	}
	rel, inside := branchRel(branch, abs)
	if !inside {
		return nil
	}
	if err := RequireBranchWorkspace(tc); err != nil {
		return err
	}
	return tc.Source.BranchWorkspace.EnsureParents(ctx, rel)
}

// AgentLaunchAuthority rechecks, at the launch door, the worker branch, that
// no captured root was removed or moved since the context was built, and the
// live action lease that admitted an agent command under its bound identity.
func AgentLaunchAuthority(tctx ToolContext, confinement *confine.Confinement, lease *confine.ActionLease, identity confine.EgressCommand) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := ValidateWorkerBranch(ctx, tctx); err != nil {
			return err
		}
		if reject := ValidateRootsCurrent(tctx); reject != nil {
			return reject
		}
		return lease.ValidateLaunch(ctx, confinement, identity)
	}
}

// RequiresWorkerBranch reports whether the named tool must claim a private
// write-worker branch before Run (catalog requires_worker_branch).
func RequiresWorkerBranch(tool string) bool {
	return slices.Contains(workerBranchTools, strings.TrimSpace(tool))
}
