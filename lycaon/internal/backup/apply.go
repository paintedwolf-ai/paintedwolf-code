package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/editoroutbox"
	"github.com/lycaon/lycaon/internal/localdata"
)

type pendingRestore struct {
	markerPath          string
	marker              PendingMarker
	pendingSet          map[string]struct{}
	stagedFiles         map[string]string
	progressFiles       int
	progressBytes       int64
	progressIdentity    string
	progressUnavailable bool
	// completed counts finished steps: the files in order, then the deletions.
	completed int
}

// ApplyPending resumes a staged restore before the store opens.
// Failures retain recovery state and enter recovery mode.
func ApplyPending(ctx context.Context, configDir string) error {
	restore, err := loadPendingRestore(configDir)
	if err != nil {
		return unapplicableRestore(err)
	}
	if restore == nil {
		return nil
	}
	release, err := editoroutbox.Acquire(ctx, configDir)
	if err != nil {
		return unapplicableRestore(err)
	}
	defer release()
	if err := restore.apply(ctx, configDir); err != nil {
		if ctx.Err() != nil {
			// An ended start says nothing about the restore, which resumes at the next one.
			return err
		}
		return unapplicableRestore(errors.Join(err, restore.recordFailure(err)))
	}
	if err := os.RemoveAll(restore.marker.StagingDir); err != nil {
		slog.WarnContext(ctx, "could not remove staging of a completed restore", "path", restore.marker.StagingDir, "error", err)
	}
	return nil
}

// unapplicableRestore keeps recovery actions available after a failed apply.
func unapplicableRestore(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if classified := db.ClassifyStoreFailure(err); errors.Is(classified, db.ErrStoreIncompatible) {
		return classified
	}
	return &db.StoreIncompatibleError{
		Reason: db.RecoveryReasonIntegrityFailed,
		Detail: fmt.Sprintf("a staged restore could not be applied: %v", err),
	}
}

func (r *pendingRestore) apply(ctx context.Context, configDir string) error {
	if err := r.prepareFileDestinations(configDir); err != nil {
		return err
	}
	if err := r.installFiles(ctx, configDir); err != nil {
		return err
	}
	if err := r.deleteFiles(configDir); err != nil {
		return err
	}
	if err := r.replaceDirectories(configDir); err != nil {
		return err
	}
	if r.marker.Operation == PendingOperationFreshStart {
		if err := localdata.ResetStoreDependents(ctx, filepath.Join(configDir, r.marker.liveRelPath(storeRelPath))); err != nil {
			return fmt.Errorf("clear replaced-store dependents: %w", err)
		}
	}
	return r.commit()
}

func (r *pendingRestore) prepareFileDestinations(configDir string) error {
	for _, rel := range r.marker.RetainedBranchTrees {
		if err := ensureDirectoryPath(configDir, filepath.Join(configDir, filepath.FromSlash(rel))); err != nil {
			return err
		}
	}
	for _, fe := range r.marker.Files {
		dest, err := joinUnder(configDir, r.marker.liveRelPath(fe.RelPath))
		if err != nil {
			return fmt.Errorf("resolve %s: %w", fe.RelPath, err)
		}
		if err := ensureDirectoryPath(configDir, filepath.Dir(dest)); err != nil {
			return fmt.Errorf("prepare parent for %s: %w", fe.RelPath, err)
		}
		info, err := os.Lstat(dest)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect %s: %w", fe.RelPath, err)
		}
		if info.IsDir() {
			if err := os.RemoveAll(dest); err != nil {
				return fmt.Errorf("replace directory at %s: %w", fe.RelPath, err)
			}
			if err := syncDirectory(filepath.Dir(dest)); err != nil {
				return fmt.Errorf("sync prepared %s: %w", fe.RelPath, err)
			}
		}
	}
	return nil
}

func (r *pendingRestore) installFiles(ctx context.Context, configDir string) error {
	for r.completed < len(r.marker.Files) {
		fe := r.marker.Files[r.completed]
		src := r.stagedFiles[fe.RelPath]
		dest := filepath.Join(configDir, filepath.FromSlash(r.marker.liveRelPath(fe.RelPath)))
		if err := installFileAtomic(ctx, configDir, src, dest, fe); err != nil {
			return fmt.Errorf("install %s: %w", fe.RelPath, err)
		}
		// Remove database journals before recording progress.
		if err := clearSQLiteSidecars(dest, fe.RelPath == storeRelPath); err != nil {
			return fmt.Errorf("clear stale sidecars for %s: %w", fe.RelPath, err)
		}
		sum, size, err := installedDigest(dest, fe.Kind)
		if err != nil {
			return fmt.Errorf("verify %s: %w", fe.RelPath, err)
		}
		if sum != fe.SHA256 || size != fe.Size {
			return fmt.Errorf("hash mismatch after install %s", fe.RelPath)
		}
		if err := r.recordCompleted(fe.Size); err != nil {
			return fmt.Errorf("record progress: %w", err)
		}
	}
	return nil
}

func makeTreeWritable(root string) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // Making a tree writable is best effort; an entry it cannot read stays as it is.
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o700) //nolint:gosec // A directory needs its search bit; the tree is the engine's own restore staging.
		} else if d.Type().IsRegular() {
			_ = os.Chmod(p, 0o600) //nolint:gosec // The tree is the engine's own restore staging, under its owner-only root.
		}
		return nil
	})
}

func (r *pendingRestore) deleteFiles(configDir string) error {
	for r.completed < len(r.marker.Files)+len(r.marker.DeleteRelPaths) {
		rel := r.marker.DeleteRelPaths[r.completed-len(r.marker.Files)]
		dest, err := joinUnder(configDir, rel)
		if err != nil {
			return fmt.Errorf("resolve delete %s: %w", rel, err)
		}
		_ = os.Chmod(filepath.Dir(dest), 0o700) //nolint:gosec // A directory needs its search bit.
		if info, sErr := os.Lstat(dest); sErr == nil && info.Mode().IsRegular() {
			_ = os.Chmod(dest, 0o600)
		}
		removeErr := os.Remove(dest)
		if removeErr != nil && !os.IsNotExist(removeErr) {
			return fmt.Errorf("delete %s: %w", rel, removeErr)
		}
		if removeErr == nil {
			if err := syncDirectory(filepath.Dir(dest)); err != nil {
				return fmt.Errorf("sync delete %s: %w", rel, err)
			}
		}
		if err := r.recordCompleted(0); err != nil {
			return fmt.Errorf("record delete progress: %w", err)
		}
	}
	return nil
}

func (r *pendingRestore) replaceDirectories(configDir string) error {
	for _, dir := range r.marker.ReplaceRelDirs {
		liveDir := filepath.Join(configDir, filepath.FromSlash(dir))
		if err := r.reconcileDirectory(liveDir, dir); err != nil {
			return fmt.Errorf("reconcile %s: %w", dir, err)
		}
	}
	return nil
}

func (r *pendingRestore) reconcileDirectory(liveDir, relDir string) error {
	entries, err := os.ReadDir(liveDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	_ = os.Chmod(liveDir, 0o700) //nolint:gosec // A directory needs its search bit.
	removed := false
	for _, entry := range entries {
		rel := relDir + "/" + entry.Name()
		path := filepath.Join(liveDir, entry.Name())
		if !r.keepsDirectoryEntry(rel) {
			makeTreeWritable(path)
			if err := os.RemoveAll(path); err != nil {
				return fmt.Errorf("clear %s: %w", rel, err)
			}
			removed = true
			continue
		}
		if entry.IsDir() {
			if err := r.reconcileDirectory(path, rel); err != nil {
				return err
			}
		}
	}
	if removed {
		return syncDirectory(liveDir)
	}
	return nil
}

func (r *pendingRestore) keepsDirectoryEntry(rel string) bool {
	for _, root := range r.marker.RetainedBranchTrees {
		if rel == root || strings.HasPrefix(root, rel+"/") {
			return true
		}
	}
	if _, keeps := r.pendingSet[rel]; keeps {
		return true
	}
	prefix := rel + "/"
	for pending := range r.pendingSet {
		if strings.HasPrefix(pending, prefix) {
			return true
		}
	}
	return false
}

// commit ends the transaction. Staging stays complete until the marker's removal
// is durable, because a marker that comes back needs every staged file again.
func (r *pendingRestore) commit() error {
	if err := os.Remove(r.markerPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clear marker: %w", err)
	}
	if err := syncDirectory(filepath.Dir(r.markerPath)); err != nil {
		return fmt.Errorf("sync cleared marker: %w", err)
	}
	return nil
}
