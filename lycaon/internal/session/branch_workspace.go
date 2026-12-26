package session

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspace"
)

type branchWorkspace struct {
	branchRoot string
}

var _ tools.BranchWorkspace = (*branchWorkspace)(nil)

func newBranchWorkspace(branchRoot string) (tools.BranchWorkspace, error) {
	branchRoot = strings.TrimSpace(branchRoot)
	if branchRoot == "" || !filepath.IsAbs(branchRoot) {
		return nil, fmt.Errorf("absolute worker branch root required")
	}
	return &branchWorkspace{branchRoot: filepath.Clean(branchRoot)}, nil
}

func (b *branchWorkspace) ValidateMeta(ctx context.Context) error {
	_, err := b.layout(ctx)
	return err
}

func (b *branchWorkspace) layout(ctx context.Context) (workspace.SandboxLayout, error) {
	if b == nil {
		return workspace.SandboxLayout{}, fmt.Errorf("branch workspace not configured")
	}
	if err := ctx.Err(); err != nil {
		return workspace.SandboxLayout{}, err
	}
	return workspace.LoadBranchLayout(b.branchRoot)
}

func (b *branchWorkspace) EnsureParents(ctx context.Context, branchRel string) error {
	layout, err := b.layout(ctx)
	if err != nil {
		return err
	}
	if len(layout.Roots) == 1 {
		return workspace.EnsureParents(b.branchRoot, branchRel)
	}
	dir, rel, _ := strings.Cut(filepath.ToSlash(branchRel), "/")
	if _, ok := projectroot.RootForBranchRel(layout.Roots, dir); !ok {
		return fmt.Errorf("unknown branch root %q", dir)
	}
	return workspace.EnsureParents(filepath.Join(b.branchRoot, dir), rel)
}
