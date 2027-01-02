package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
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
	empty, err := clearFinderMetadata(path, info)
	if err != nil || !empty {
		return false, err
	}
	if err := syscall.Rmdir(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		if empty, readErr := dirIsEmpty(path); readErr == nil && !empty {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Windows needs both directory handles closed before removing the folder.
func clearFinderMetadata(path string, info os.FileInfo) (bool, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	folder, err := root.Open(".")
	if err != nil {
		return false, err
	}
	defer func() { _ = folder.Close() }()
	opened, err := folder.Stat()
	if err != nil {
		return false, err
	}
	if !os.SameFile(info, opened) {
		return false, fseffect.ErrPostcondition
	}
	empty, err := folderIsEmpty(folder)
	if err != nil || !empty {
		return false, err
	}
	if err := root.Remove(fseffect.FinderFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return true, nil
}

// dirIsEmpty reports whether a folder holds nothing but Finder's own file.
func dirIsEmpty(dir string) (bool, error) {
	folder, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = folder.Close() }()
	return folderIsEmpty(folder)
}

func folderIsEmpty(folder *os.File) (bool, error) {
	entries, err := folder.ReadDir(-1)
	if err != nil {
		return false, err
	}
	if len(entries) != 1 {
		return len(entries) == 0, nil
	}
	info, err := entries[0].Info()
	if err != nil {
		return false, err
	}
	return fseffect.FinderMetadata(entries[0].Name(), info.Mode().IsRegular()), nil
}

// DraftFolders returns the two places a project's draft can be: its workspace, and
// where a save to a folder moves it aside.
func DraftFolders(dataDir, projectID string) []string {
	draft := enginepaths.DraftWorkspaceUnder(dataDir, projectID)
	return []string{draft, promotedDraftRemovalPath(draft)}
}

// leftoverDraft returns the folder where a save to a folder may have left files
// of the person: the prepared copy of a stopped or canceling save, or after
// commit the old draft path unless the folder there is known to be gone or
// empty; then the place the draft was moved to is named. The folders themselves
// are the record. While a save goes on, they only wait for its next step.
func leftoverDraft(ctx context.Context, p *Project) (string, error) {
	if p.Promotion != nil && p.Promotion.RecoveryCode == PromotionRecoveryNone && !p.Promotion.CancelRequested && !p.Promotion.Outcome.StoreFailed {
		return "", nil
	}
	if p.IsDraft {
		return strandedCopy(ctx, p.Promotion), nil
	}
	base, err := configdir.Root()
	if err != nil {
		return "", fmt.Errorf("old draft workspace: %w", err)
	}
	for _, path := range DraftFolders(base, p.ID) {
		empty, err := dirIsEmpty(path)
		if errors.Is(err, os.ErrNotExist) || (err == nil && empty) {
			continue
		}
		return path, nil
	}
	if p.Promotion != nil && p.Promotion.ReservationPath != "" {
		empty, err := dirIsEmpty(p.Promotion.ReservationPath)
		if err == nil && !empty {
			return p.Promotion.ReservationPath, nil
		}
	}
	return "", nil
}

// strandedCopy returns the prepared copy of a stopped or canceling save when it
// may hold files the host did not write, reading the recorded refusal state
// instead of re-hashing the copy on every Get/List.
func strandedCopy(_ context.Context, promotion *Promotion) string {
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
	if promotion.RecoveryCode == PromotionRecoveryStepFailed && stageRemovalStopped(promotion) {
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
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if a == b {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}
