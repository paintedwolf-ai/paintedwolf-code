package tools

import (
	"context"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
)

// BranchWorkspace validates and prepares a complete worker branch.
type BranchWorkspace interface {
	ValidateMeta(ctx context.Context) error
	EnsureParents(ctx context.Context, branchRel string) error
	// Watch calls changed after the branch tree was replaced or removed, when
	// ValidateMeta can have started to refuse.
	Watch(changed func()) (stop func())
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

// AgentCommandLaunch binds both command and terminal launches to the live
// action, the worker branch and its observation of writes.
func AgentCommandLaunch(tctx ToolContext, subject string, confinement *confine.Confinement, lease *confine.ActionLease, identity confine.EgressCommand) exec.LaunchPlan {
	launch := exec.AgentLaunch(exec.LaunchAgentCommand, subject, confinement)
	launch.RecordStart = tctx.Source.RecordViewProcess
	launch.CurrentAuthority = func(ctx context.Context) error {
		if err := ValidateWorkerBranch(ctx, tctx); err != nil {
			return err
		}
		if reject := ValidateRootsCurrent(tctx); reject != nil {
			return reject
		}
		return lease.ValidateLaunch(ctx, confinement, identity)
	}
	job := strings.TrimSpace(tctx.Identity.WorkerJobID)
	branch := strings.TrimSpace(tctx.Source.WorkerBranchRoot)
	if coord := tctx.Source.WorkerCoord; coord != nil && job != "" && branch != "" {
		launch.BeginWriteAccess = func(box *confine.Confinement) func(bool) {
			if canWriteBranch(box, branch) {
				return coord.BeginWorkerEffect(job)
			}
			return nil
		}
	}
	return launch
}

// An unavailable boundary cannot establish that the worker folder was read-only.
func canWriteBranch(box *confine.Confinement, branch string) bool {
	boundary := confine.BoundaryOf(box)
	if !boundary.Applied || confine.PathWithinRoots(branch, boundary.WriteRoots) {
		return true
	}
	inside := func(path string) bool { return confine.PathWithinRoots(path, []string{branch}) }
	if slices.ContainsFunc(boundary.WriteRoots, inside) || slices.ContainsFunc(box.GrantedPaths.WriteFiles, inside) {
		return true
	}
	overlaps := func(grant confine.ProtectedPathGrant) bool {
		return inside(grant.ResolvedPath) || grant.Subtree && confine.PathWithinRoots(branch, []string{grant.ResolvedPath})
	}
	return slices.ContainsFunc(box.ProtectedWriteGrants, overlaps) || slices.ContainsFunc(box.PolicyWriteGrants, overlaps)
}

// RequiresWorkerBranch reports whether the named tool must claim a private
// write-worker branch before Run (catalog requires_worker_branch).
func RequiresWorkerBranch(tool string) bool {
	return slices.Contains(workerBranchTools, strings.TrimSpace(tool))
}
