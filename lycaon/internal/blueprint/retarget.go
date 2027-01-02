package blueprint

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/blueprintfile"
)

const retargetRollbackTimeout = 5 * time.Second

// BeforeRetarget runs after the destination is chosen and before the file moves.
type BeforeRetarget func(ctx context.Context, projectID, from, to string)

// AfterRetarget runs after the file has moved so host bindings can follow.
type AfterRetarget func(ctx context.Context, projectID, from, to string) error

// RetargetToTitle moves a provisional convention file onto the declared title's slug.
// Locked (non-provisional) paths and placeholder titles are no-ops.
func (m *Manager) RetargetToTitle(ctx context.Context, projectID, path, title string) (string, error) {
	projectID = strings.TrimSpace(projectID)
	path = filepath.ToSlash(strings.TrimSpace(path))
	if projectID == "" {
		return "", fmt.Errorf("project_id required")
	}
	if err := ValidateConventionPath(path); err != nil {
		return "", err
	}
	if !IsProvisionalPath(path) {
		return path, nil
	}
	if blueprintfile.IsPlaceholderTitle(title) {
		return path, nil
	}
	normalized, err := NormalizeBlueprintDisplayTitle(title)
	if err != nil {
		return "", err
	}
	to, err := m.chooseRetargetDestination(ctx, projectID, normalized, path)
	if err != nil {
		return "", err
	}
	if to == path {
		return path, nil
	}
	if m.BeforeRetarget != nil {
		m.BeforeRetarget(ctx, projectID, path, to)
	}
	if err := m.Store.Rename(ctx, projectID, path, to); err != nil {
		return "", err
	}
	if m.Approvals != nil {
		if err := m.Approvals.Relocate(ctx, projectID, path, to); err != nil {
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), retargetRollbackTimeout)
			defer cancel()
			rollbackErr := m.Store.Rename(rollbackCtx, projectID, to, path)
			return "", errors.Join(err, rollbackErr)
		}
	}
	if m.AfterRetarget != nil {
		if err := m.AfterRetarget(ctx, projectID, path, to); err != nil {
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), retargetRollbackTimeout)
			defer cancel()
			var approvalRollbackErr error
			if m.Approvals != nil {
				approvalRollbackErr = m.Approvals.Relocate(rollbackCtx, projectID, to, path)
			}
			fileRollbackErr := m.Store.Rename(rollbackCtx, projectID, to, path)
			return "", errors.Join(err, approvalRollbackErr, fileRollbackErr)
		}
	}
	return to, nil
}

func (m *Manager) chooseRetargetDestination(ctx context.Context, projectID, normalizedTitle, from string) (string, error) {
	to, err := m.Store.FreePath(ctx, projectID, normalizedTitle, from)
	if err != nil {
		return "", err
	}
	if m.Approvals == nil || to == from {
		return to, nil
	}
	occupied, err := m.Approvals.HasHistory(ctx, projectID, to)
	if err != nil {
		return "", err
	}
	if !occupied {
		return to, nil
	}
	var probeErr error
	candidate := MintUniquePath(normalizedTitle, time.Now(), func(rel string) bool {
		if probeErr != nil {
			return false
		}
		if rel == from {
			return false
		}
		if _, err := m.Store.Get(ctx, projectID, rel); err == nil {
			return true
		} else if !errors.Is(err, ErrNotFound) {
			probeErr = err
			return false
		}
		hasHistory, err := m.Approvals.HasHistory(ctx, projectID, rel)
		if err != nil {
			probeErr = err
			return false
		}
		return hasHistory
	})
	if probeErr != nil {
		return "", probeErr
	}
	return candidate, nil
}
