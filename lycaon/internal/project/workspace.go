package project

import (
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
)

// WorkspaceID identifies the physical roots currently resolved for the project.
func (p *Project) WorkspaceID() string {
	if p == nil {
		return ""
	}
	roots := p.SourceRoots()
	attached := roots[:0:0]
	for _, root := range roots {
		if !root.Outside {
			attached = append(attached, root)
		}
	}
	return sourceworkspace.ID(p.ID, attached)
}

// ResolveWorkspaceRoot selects an attachment and returns its automatic working path when available.
func ResolveWorkspaceRoot(p *Project, workspaceRootID string) (rootID, workspacePath string, err error) {
	roots := p.SourceRoots()
	if len(roots) == 0 {
		return "", "", nil
	}
	root, err := projectroot.ActiveRoot(roots, workspaceRootID)
	if errors.Is(err, projectroot.ErrUnknownRootLabel) {
		return "", "", fmt.Errorf("%w: workspace_root_id %s", ErrNotFound, strings.TrimSpace(workspaceRootID))
	}
	if err != nil {
		return "", "", ErrRootNotFound
	}
	if confine.PathObservationRestricted(root.Path) {
		return root.ID, "", nil
	}
	return root.ID, root.Path, nil
}

// WithWorktree applies one durable checkout binding to the current root set.
func WithWorktree(p *Project, binding Binding) *Project {
	if p == nil {
		return nil
	}
	substituted := SubstituteWorktreeRoots(p.SourceRoots(), binding)
	paths := make(map[string]string, len(substituted))
	for _, root := range substituted {
		paths[root.ID] = root.Path
	}
	branch := sourcebranch.ForWorktree(binding.ID)
	if sameCheckoutRoot(binding.Toplevel, binding.WorktreePath) {
		branch = sourcebranch.Trunk
	}
	out := *p
	out.SourceBranch = branch
	out.Roots = make([]Root, 0, len(p.Roots))
	out.RootBranches = make(map[string]sourcebranch.ID, len(p.Roots))
	for _, root := range p.Roots {
		path, ok := paths[root.ID]
		if !ok {
			continue
		}
		copied := root
		copied.Path = path
		out.Roots = append(out.Roots, copied)
		out.RootBranches[root.ID] = p.BranchForRoot(root.ID)
		if rootInsideToplevel(binding.Toplevel, root.Path) {
			out.RootBranches[root.ID] = branch
		}
	}
	return &out
}

func sameCheckoutRoot(a, b string) bool {
	ca := gitrepo.CanonicalDir(a)
	cb := gitrepo.CanonicalDir(b)
	return ca != "" && ca == cb
}

// BranchForRoot preserves sharing for roots outside a bound worktree. The
// outside namespace has one history, on the trunk.
func (p *Project) BranchForRoot(rootID string) sourcebranch.ID {
	if rootID != "" && rootID == p.Outside.ID {
		return sourcebranch.Trunk
	}
	if branch, ok := p.RootBranches[rootID]; ok {
		return branch
	}
	return p.SourceBranch
}
