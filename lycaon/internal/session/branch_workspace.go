package session

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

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
	if b == nil {
		return fmt.Errorf("branch workspace not configured")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := workspace.LoadBranchLayout(b.branchRoot)
	return err
}
