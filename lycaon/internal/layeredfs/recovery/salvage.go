package recovery

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// repositoriesDirName is where a quarantine keeps the repositories whose state no checkpoint holds.
const repositoriesDirName = "repositories"

// copyRepositories copies each named repository folder. The copies still borrow the objects that
// the originals borrowed.
func copyRepositories(staging string, repositories map[string]string) (int64, error) {
	var total int64
	for name, dir := range repositories {
		written, err := copyWorkingTree(dir, filepath.Join(staging, repositoriesDirName, name))
		total += written
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// PreserveInterruptedWorkingStorage salvages incomplete working state into a quarantine directory
// and records an InterruptedWorkingRecord and BucketInterruptedWorkingData inventory entry.
// unkept names the known paths of which the storage holds nothing to salvage.
// repositories names the folders of repositories whose state no checkpoint holds.
func (c *Coordinator) PreserveInterruptedWorkingStorage(
	workspace WorkspaceID,
	round RoundID,
	viewID, baseCheckpointID, backingDir string,
	repositories map[string]string,
	phase TransitionPhase,
	op string,
	knownPaths, unkept []layeredfs.QualifiedPath,
	unknownScope bool,
	diag string,
) (*InterruptedWorkingRecord, error) {
	if phase == "" {
		phase = PhaseActiveMutation
	}
	return preserveInQuarantine(c, InterruptedWorkingRecord{
		WorkerID: string(workspace), RoundID: round, ViewID: viewID, BaseCheckpointID: baseCheckpointID, InterruptedPhase: phase, Diagnostic: diag,
	}, func(staging string) (salvagedWork, error) {
		paths, inferredOp, inferredUnknown, copiedBytes, err := salvageBackingDir(backingDir, staging, knownPaths, op, unknownScope)
		if err != nil {
			return salvagedWork{}, err
		}
		written, err := copyRepositories(staging, repositories)
		return salvagedWork{paths: paths, op: inferredOp, unkept: unkept, unknownScope: inferredUnknown, bytes: copiedBytes + written}, err
	})
}

// InterruptedRoundFolder is where the salvaged work of one round is kept.
func (c *Coordinator) InterruptedRoundFolder(workspace WorkspaceID, round RoundID) string {
	return interruptedRoundDir(c, workspace, round)
}

// salvagedWork is what filling a quarantine reports for its record and inventory entry.
type salvagedWork struct {
	paths        []layeredfs.QualifiedPath
	op           string
	linked       []layeredfs.QualifiedPath
	unkept       []layeredfs.QualifiedPath
	unknownScope bool
	bytes        int64
}

// preserveInQuarantine fills the view's quarantine in staging, promotes it and writes its record.
func preserveInQuarantine(c *Coordinator, rec InterruptedWorkingRecord, fill func(staging string) (salvagedWork, error)) (*InterruptedWorkingRecord, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	preserved, err := preserveInQuarantineLocked(c, rec, fill)
	if errors.Is(err, syscall.ENOSPC) && c.ReleaseSpaceReserve() {
		return preserveInQuarantineLocked(c, rec, fill)
	}
	return preserved, err
}

func preserveInQuarantineLocked(c *Coordinator, rec InterruptedWorkingRecord, fill func(staging string) (salvagedWork, error)) (*InterruptedWorkingRecord, error) {
	dir := interruptedRoundDir(c, WorkspaceID(rec.WorkerID), rec.RoundID)
	if err := ensureInterruptedRoundDir(c, dir); err != nil {
		return nil, err
	}
	id, existing, err := interruptedRecordLocked(dir, rec)
	if err != nil {
		return nil, fmt.Errorf("recovery: read interrupted records of %s: %w", rec.ViewID, err)
	}
	if existing != nil {
		return existing, nil
	}
	// The record lands last, so a partial quarantine is never reported as preserved.
	quarantineDir := filepath.Join(dir, id)
	staging := quarantineDir + ".staging"
	if err := os.RemoveAll(staging); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return nil, err
	}
	work, err := fill(staging)
	if err != nil {
		_ = os.RemoveAll(staging)
		return nil, fmt.Errorf("recovery: salvage working storage of %s: %w", rec.ViewID, err)
	}
	if err := syncStagedTree(staging); err != nil {
		_ = os.RemoveAll(staging)
		return nil, err
	}
	if err := os.RemoveAll(quarantineDir); err != nil {
		return nil, err
	}
	if err := os.Rename(staging, quarantineDir); err != nil {
		_ = os.RemoveAll(staging)
		return nil, err
	}
	rec.FormatVersion, rec.ID, rec.QuarantineDir, rec.CreatedAt = FormatVersion, id, quarantineDir, time.Now().UTC()
	rec.InterruptedOp, rec.AffectedPaths, rec.UnknownScope = work.op, work.paths, work.unknownScope
	rec.LinkedPaths, rec.UnkeptPaths = work.linked, work.unkept
	if err := upsertInventoryLocked(c, InventoryEntry{
		ID:           "inv-interrupted-" + id,
		Bucket:       BucketInterruptedWorkingData,
		WorkerID:     rec.WorkerID,
		ViewID:       rec.ViewID,
		CheckpointID: rec.BaseCheckpointID,
		Path:         quarantineDir,
		Bytes:        work.bytes,
		PinnedBy:     []string{rec.WorkerID},
	}); err != nil {
		return nil, err
	}
	if err := writeAtomicJSON(c, dir, id+".json", rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// interruptedRecordLocked returns the record that a retried salvage of the round's view already
// finished, or the id of the next one. A record that cannot be decoded stays where it is and does
// not stop the work from being kept again.
func interruptedRecordLocked(dir string, rec InterruptedWorkingRecord) (string, *InterruptedWorkingRecord, error) {
	base := "intr-" + escapeInterruptedSegment(rec.WorkerID) + "-" + escapeInterruptedSegment(rec.ViewID)
	id := base
	for n := 2; ; n++ {
		existing, ok, err := loadInterruptedRecordLocked(dir, id)
		if err != nil && !errors.Is(err, ErrCorruptRecoveryMetadata) && !errors.Is(err, ErrUnsupportedFormatVersion) {
			return "", nil, err
		}
		if err == nil && !ok {
			return id, nil, nil
		}
		if err == nil && existing.ID == id && existing.QuarantineDir == filepath.Join(dir, id) && existing.WorkerID == rec.WorkerID && existing.RoundID == rec.RoundID && existing.ViewID == rec.ViewID {
			return id, existing, nil
		}
		id = fmt.Sprintf("%s.%d", base, n)
	}
}

// ensureInterruptedRoundDir creates and flushes the round's directory and those above it.
func ensureInterruptedRoundDir(c *Coordinator, dir string) error {
	rel, err := filepath.Rel(c.interruptedDir, dir)
	if err != nil {
		return err
	}
	_, err = fseffect.MkdirAll(fseffect.Location{Root: c.interruptedDir, Rel: rel}, 0o700)
	return err
}

// syncStagedTree flushes every staged directory, so what the record will name survives the
// source being deleted. A staged file is flushed by its copy or is the worker's own inode.
func syncStagedTree(staging string) error {
	root, err := os.OpenRoot(staging)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return filepath.WalkDir(staging, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || !entry.IsDir() {
			return walkErr
		}
		rel, err := filepath.Rel(staging, path)
		if err != nil {
			return err
		}
		return fseffect.SyncDirectory(root, rel)
	})
}

func salvageBackingDir(
	backingDir, quarantineDir string,
	knownPaths []layeredfs.QualifiedPath,
	op string,
	unknownScope bool,
) ([]layeredfs.QualifiedPath, string, bool, int64, error) {
	seen := make(map[layeredfs.QualifiedPath]struct{}, len(knownPaths))
	var out []layeredfs.QualifiedPath
	addPath := func(qp layeredfs.QualifiedPath) {
		if qp.RootID == "" || qp.Rel == "" {
			return
		}
		if _, ok := seen[qp]; !ok {
			seen[qp] = struct{}{}
			out = append(out, qp)
		}
	}
	for _, qp := range knownPaths {
		addPath(qp)
	}
	if strings.TrimSpace(backingDir) != "" {
		raw, err := os.ReadFile(filepath.Join(backingDir, "journal", "journal.json"))
		if err == nil {
			if snap, pErr := layeredfs.ParseJournalSnapshot(raw); pErr == nil {
				for _, jop := range snap.Operations {
					addPath(jop.Path)
					if jop.SourcePath != nil {
						addPath(*jop.SourcePath)
					}
					if op == "" {
						op = string(jop.Kind)
					}
				}
				for _, ch := range snap.Changes {
					addPath(ch.Path)
				}
			} else {
				unknownScope = true
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			unknownScope = true
		}
	}
	if err := os.MkdirAll(quarantineDir, 0o700); err != nil {
		return nil, "", false, 0, err
	}
	copiedBytes, err := copyWorkingTree(backingDir, filepath.Join(quarantineDir, "backing"))
	if err != nil {
		return nil, "", false, 0, err
	}
	if len(out) == 0 && (copiedBytes > 0 || unknownScope) {
		unknownScope = true
	}
	return out, op, unknownScope, copiedBytes, nil
}

func loadInterruptedRecordLocked(dir, id string) (*InterruptedWorkingRecord, bool, error) {
	raw, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var rec InterruptedWorkingRecord
	if err := decodeVersionedJSON(raw, &rec); err != nil {
		return nil, false, err
	}
	return &rec, true, nil
}

// copyWorkingTree fails on any entry it cannot preserve, so a full disk leaves the source
// in place and the salvage retryable instead of a quarantine missing content.
func copyWorkingTree(srcDir, dstDir string) (int64, error) {
	if strings.TrimSpace(srcDir) == "" {
		return 0, nil
	}
	if _, err := os.Lstat(srcDir); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	var total int64
	err := filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dstDir, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o700)
		case d.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case d.Type().IsRegular():
			n, err := copyWorkingFile(p, target)
			total += n
			return err
		}
		return nil
	})
	return total, err
}

func copyWorkingFile(src, dst string) (written int64, err error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	written, copyErr := io.Copy(out, in)
	return written, errors.Join(copyErr, fssync.File(out), out.Close())
}

// discardInterruptedCopies removes the preserved copies of a view's working storage once that view
// resumed the storage itself.
func (c *Coordinator) discardInterruptedCopies(workerID, viewID string) error {
	records, err := c.ListInterruptedRecords(workerID)
	var unread *UnreadInterruptedRecordsError
	if err != nil && !errors.As(err, &unread) {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	syncedDirs := map[string]struct{}{}
	for _, rec := range records {
		if rec.ViewID != viewID {
			continue
		}
		if err := os.RemoveAll(rec.QuarantineDir); err != nil {
			return err
		}
		recordPath := rec.QuarantineDir + ".json"
		if err := os.Remove(recordPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		syncedDirs[filepath.Dir(recordPath)] = struct{}{}
	}
	for dirPath := range syncedDirs {
		dir, err := os.Open(dirPath)
		if err != nil {
			return err
		}
		if err := errors.Join(fssync.File(dir), dir.Close()); err != nil {
			return err
		}
	}
	return nil
}
