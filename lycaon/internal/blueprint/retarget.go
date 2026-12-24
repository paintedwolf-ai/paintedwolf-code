package blueprint

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/blueprintfile"
)

// BeforeRetarget runs after the destination is chosen and before the file moves.
type BeforeRetarget func(ctx context.Context, projectID, from, to string)

// MoveRecords changes from to to in every record that names it, in one
// transaction whose last step is move. An error means that no record changed.
type MoveRecords func(ctx context.Context, projectID, from, to string, move func() error) error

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
	to, err := m.Store.FreePath(ctx, projectID, normalized, path)
	if err != nil {
		return "", err
	}
	if to == path {
		return path, nil
	}
	if m.BeforeRetarget != nil {
		m.BeforeRetarget(ctx, projectID, path, to)
	}
	if err := m.moveWithRecords(ctx, projectID, path, to); err != nil {
		return "", err
	}
	return to, nil
}

// moveWithRecords moves the file back when its records could not follow.
func (m *Manager) moveWithRecords(ctx context.Context, projectID, from, to string) error {
	if m.MoveRecords == nil {
		return m.Store.Rename(ctx, projectID, from, to)
	}
	moved := false
	err := m.MoveRecords(ctx, projectID, from, to, func() error {
		err := m.Store.Rename(ctx, projectID, from, to)
		moved = err == nil
		return err
	})
	if err != nil && moved {
		return errors.Join(err, m.Store.Rename(context.WithoutCancel(ctx), projectID, to, from))
	}
	return err
}
