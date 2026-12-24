package blueprint

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/blueprintfile"
)

// BeforeRetarget runs after the destination is chosen and before the file moves.
type BeforeRetarget func(ctx context.Context, projectID, from, to string)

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
	if err := m.move(ctx, projectID, path, to); err != nil {
		return "", err
	}
	return to, nil
}
