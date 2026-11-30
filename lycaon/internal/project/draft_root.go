package project

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
)

const draftScratchRootLabel = "Draft"

// DraftWorkspaceDir creates a project's scratch directory.
func DraftWorkspaceDir(projectID string) (string, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return "", fmt.Errorf("project id is required")
	}
	base, err := configdir.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir := enginepaths.DraftWorkspaceUnder(base, projectID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// ensureDraftScratchRoot attaches a draft's scratch root.
func ensureDraftScratchRoot(ctx context.Context, projectID string, attach func(AttachRootParams) (Root, error)) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scratch, err := DraftWorkspaceDir(projectID)
	if err != nil {
		return nil, fmt.Errorf("draft workspace: %w", err)
	}
	return nil, attachDraftScratchRoot(scratch, attach)
}

// ensureReservedDraftScratchRoot reuses an empty scratch directory from an
// interrupted reservation and returns rollback cleanup for a new directory.
func ensureReservedDraftScratchRoot(ctx context.Context, projectID string, attach func(AttachRootParams) (Root, error)) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	base, err := configdir.UserConfigDir()
	if err != nil {
		return nil, fmt.Errorf("draft workspace: %w", err)
	}
	scratch := enginepaths.DraftWorkspaceUnder(base, projectID)
	if filepath.Dir(scratch) != filepath.Clean(enginepaths.DraftsRootUnder(base)) {
		return nil, ErrDraftWorkspaceOccupied
	}
	var rollback func()
	info, err := os.Lstat(scratch)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(scratch), 0o700); err != nil {
			return nil, fmt.Errorf("draft workspace: %w", err)
		}
		if err := os.Mkdir(scratch, 0o700); err != nil {
			return nil, fmt.Errorf("draft workspace: %w", err)
		}
		created, err := os.Lstat(scratch)
		if err != nil {
			return nil, fmt.Errorf("identify reserved draft workspace: %w", err)
		}
		if !created.IsDir() {
			return nil, ErrDraftWorkspaceOccupied
		}
		rollback = func() {
			latest, err := os.Lstat(scratch)
			if err != nil || !os.SameFile(created, latest) {
				return
			}
			if err := os.Remove(scratch); err != nil && !errors.Is(err, fs.ErrNotExist) {
				slog.DebugContext(ctx, "reserved draft workspace remains after rollback", "project_id", projectID, "err", err)
			}
		}
	case err != nil:
		return nil, fmt.Errorf("draft workspace: %w", err)
	case !info.Mode().IsDir():
		return nil, ErrDraftWorkspaceOccupied
	default:
		entries, readErr := os.ReadDir(scratch)
		if readErr != nil {
			return nil, fmt.Errorf("draft workspace: %w", readErr)
		}
		if len(entries) > 0 {
			return nil, ErrDraftWorkspaceOccupied
		}
	}
	return rollback, attachDraftScratchRoot(scratch, attach)
}

func attachDraftScratchRoot(scratch string, attach func(AttachRootParams) (Root, error)) error {
	isPrimary := true
	if _, err := attach(AttachRootParams{
		Path:      scratch,
		Label:     draftScratchRootLabel,
		IsPrimary: &isPrimary,
	}); err != nil {
		return err
	}
	return nil
}
