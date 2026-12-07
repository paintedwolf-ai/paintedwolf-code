package capabilityadmin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/hitl"
)

func realizeApprovedEntry(ctx context.Context, entry hitl.ApprovedWriteRootCreation, parentID string) (string, func(), error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if !filepath.IsAbs(entry.Path) || filepath.Clean(entry.Path) != entry.Path || parentID == "" {
		return "", nil, fmt.Errorf("invalid approved creation target")
	}
	if entry.File {
		if confine.ControlPlaneWriteDenied(entry.Path) {
			return "", nil, fmt.Errorf("approved file no longer passes the write boundary")
		}
	} else {
		if refused, _ := confine.GrantedWriteRootRefused(entry.Path); refused {
			return "", nil, fmt.Errorf("approved directory no longer passes the write boundary")
		}
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(entry.Path))
	if err != nil || filepath.Join(parent, filepath.Base(entry.Path)) != entry.Path {
		return "", nil, fmt.Errorf("approved creation parent changed")
	}
	if hitl.RestoringChatGrant(ctx) {
		return "", nil, fmt.Errorf("created entry authority requires fresh review after restart")
	}
	loc := fseffect.Location{Root: parent, Rel: filepath.Base(entry.Path)}
	if entry.File {
		mode := os.FileMode(0o666)
		if confine.ClassifyBlockedWrite(entry.Path).Kind != confine.WriteSubjectOrdinary {
			mode = 0o600
		}
		identity, undo, err := fseffect.CreateApprovedFile(loc, parentID, mode)
		if err != nil {
			return "", nil, fmt.Errorf("create approved file: %w", err)
		}
		return identity, undo, nil
	}
	identity, undo, err := fseffect.MkdirApproved(loc, parentID)
	if err != nil {
		return "", nil, fmt.Errorf("create approved directory: %w", err)
	}
	return identity, undo, nil
}
