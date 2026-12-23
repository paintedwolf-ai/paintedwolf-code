package project

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
)

var (
	ErrNotDraft                     = fmt.Errorf("project is not a draft")
	ErrDraftRootInvariant           = fmt.Errorf("draft requires one primary draft root")
	ErrPromotionDestinationNotEmpty = fmt.Errorf("promotion destination is not empty")
)

// DraftPromotionRoot returns the engine-managed root a promotion transitions.
func DraftPromotionRoot(p *Project) (Root, error) {
	if p == nil || !p.IsDraft {
		return Root{}, ErrNotDraft
	}
	if len(p.Roots) != 1 || p.Roots[0].Kind != RootKindDraft || !p.Roots[0].IsPrimary {
		return Root{}, ErrDraftRootInvariant
	}
	return p.Roots[0], nil
}

func resolvePromotionDestination(destPath string) (string, error) {
	folder, err := ResolveExistingDir(destPath)
	if err != nil {
		return "", err
	}
	empty, err := dirIsEmpty(folder)
	if err != nil {
		return "", err
	}
	if !empty {
		return "", ErrPromotionDestinationNotEmpty
	}
	return folder, nil
}

func dirIsEmpty(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.Name() == ".DS_Store" {
			continue
		}
		return false, nil
	}
	return true, nil
}

// leftoverDraft returns the project's old draft path while it holds files that
// saving the project to a folder did not move. The folder itself is the record.
// Until cleanup ends or stops, the draft there is only waiting to be removed.
func leftoverDraft(p *Project) string {
	if p.IsDraft || (p.Promotion != nil && p.Promotion.RecoveryCode == PromotionRecoveryNone) {
		return ""
	}
	base, err := configdir.UserConfigDir()
	if err != nil {
		return ""
	}
	path := enginepaths.DraftWorkspaceUnder(base, p.ID)
	info, err := os.Lstat(path)
	if err != nil {
		return ""
	}
	if info.IsDir() {
		if empty, err := dirIsEmpty(path); err == nil && empty {
			return ""
		}
	}
	return path
}

// SamePath reports whether two paths resolve to the same directory.
func SamePath(a, b string) bool {
	a = filepath.Clean(strings.TrimSpace(a))
	b = filepath.Clean(strings.TrimSpace(b))
	if a == b {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}
