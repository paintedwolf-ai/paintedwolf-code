package capabilityadmin

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/hitl"
)

func realizeApprovedDirectory(ctx context.Context, dir hitl.ApprovedWriteRootCreation) (string, func(), error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if !filepath.IsAbs(dir.Path) || filepath.Clean(dir.Path) != dir.Path || dir.ParentIdentity == "" {
		return "", nil, fmt.Errorf("invalid approved directory target")
	}
	if refused, _ := confine.GrantedWriteRootRefused(dir.Path); refused {
		return "", nil, fmt.Errorf("approved directory no longer passes the write boundary")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir.Path))
	if err != nil || filepath.Join(parent, filepath.Base(dir.Path)) != dir.Path {
		return "", nil, fmt.Errorf("approved directory parent changed")
	}
	if hitl.RestoringChatGrant(ctx) {
		return "", nil, fmt.Errorf("created directory authority requires fresh review after restart")
	}
	identity, undo, err := fseffect.MkdirApproved(fseffect.Location{Root: parent, Rel: filepath.Base(dir.Path)}, dir.ParentIdentity)
	if err != nil {
		return "", nil, fmt.Errorf("create approved directory: %w", err)
	}
	return identity, undo, nil
}
