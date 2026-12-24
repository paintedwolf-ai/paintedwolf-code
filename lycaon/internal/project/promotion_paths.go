package project

import (
	"errors"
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

// removeIfEmpty removes the folder at path if it holds nothing, and says whether
// nothing is there now. A link or a file is not an empty folder.
func removeIfEmpty(path string) (gone bool, err error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil || !info.IsDir() {
		return false, err
	}
	empty, err := dirIsEmpty(path)
	if err != nil || !empty {
		return false, err
	}
	if err := os.Remove(filepath.Join(path, finderFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		if empty, readErr := dirIsEmpty(path); readErr == nil && !empty {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// finderFile is what Finder leaves in a folder it has shown.
const finderFile = ".DS_Store"

// dirIsEmpty reports whether a folder holds nothing but Finder's own file.
func dirIsEmpty(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.Name() == finderFile {
			continue
		}
		return false, nil
	}
	return true, nil
}

// leftoverDraft returns the project's old draft path unless the folder there is
// known to be gone or empty; then the place the draft was moved to is named.
// The folders themselves are the record. Until cleanup ends or stops, the draft
// is only waiting to be removed.
func leftoverDraft(p *Project) (string, error) {
	if p.IsDraft || (p.Promotion != nil && p.Promotion.RecoveryCode == PromotionRecoveryNone && !p.Promotion.Outcome.StoreFailed) {
		return "", nil
	}
	base, err := configdir.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("old draft workspace: %w", err)
	}
	draft := enginepaths.DraftWorkspaceUnder(base, p.ID)
	for _, path := range []string{draft, promotedDraftRemovalPath(draft)} {
		empty, err := dirIsEmpty(path)
		if errors.Is(err, os.ErrNotExist) || (err == nil && empty) {
			continue
		}
		return path, nil
	}
	return "", nil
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
