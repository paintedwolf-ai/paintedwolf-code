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

// leftoverDraft returns the folder where a save to a folder may have left files
// of the person: the prepared copy of a stopped save, or after the save the old
// draft path unless the folder there is known to be gone or empty; then a moved
// draft that was not removed. The folders are the record. While a save goes on,
// they only wait for its next step.
func leftoverDraft(p *Project) (string, error) {
	if p.Promotion != nil && p.Promotion.RecoveryCode == PromotionRecoveryNone && !p.Promotion.CancelRequested {
		return "", nil
	}
	if p.IsDraft {
		return strandedCopy(p.Promotion), nil
	}
	base, err := configdir.Root()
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

// strandedCopy returns the prepared copy of a stopped or canceling save when it
// may hold files the host did not write.
func strandedCopy(promotion *Promotion) string {
	if promotion == nil {
		return ""
	}
	_, stage := os.Lstat(promotion.StagePath)
	if errors.Is(stage, os.ErrNotExist) {
		return ""
	}
	if promotion.CancelRequested {
		return promotion.StagePath
	}
	_, reservation := os.Lstat(promotion.ReservationPath)
	_, destination := os.Lstat(promotion.DestinationPath)
	if errors.Is(reservation, os.ErrNotExist) || destination == nil {
		return ""
	}
	return promotion.StagePath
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
