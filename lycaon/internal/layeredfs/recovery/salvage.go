package recovery

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// PreserveInterruptedWorkingStorage salvages incomplete working state into a quarantine directory
// and records an InterruptedWorkingRecord and BucketInterruptedWorkingData inventory entry.
func (c *Coordinator) PreserveInterruptedWorkingStorage(workerID, viewID, baseCheckpointID, backingDir string, phase TransitionPhase, op string, knownPaths []layeredfs.QualifiedPath, unknownScope bool, diag string) (*InterruptedWorkingRecord, error) {
	return preserveInterruptedWorkingStorage(c, workerID, viewID, baseCheckpointID, backingDir, phase, op, knownPaths, unknownScope, diag)
}

func preserveInterruptedWorkingStorage(
	c *Coordinator,
	workerID, viewID, baseCheckpointID, backingDir string,
	phase TransitionPhase,
	op string,
	knownPaths []layeredfs.QualifiedPath,
	unknownScope bool,
	diag string,
) (*InterruptedWorkingRecord, error) {
	if phase == "" {
		phase = PhaseActiveMutation
	}
	return preserveInQuarantine(c, InterruptedWorkingRecord{
		WorkerID: workerID, ViewID: viewID, BaseCheckpointID: baseCheckpointID, InterruptedPhase: phase, Diagnostic: diag,
	}, func() (salvagedWork, error) {
		return salvageBackingDir(backingDir, knownPaths, op, unknownScope)
	})
}

// salvagedWork is what a quarantine is to hold, for its content, record and inventory entry.
type salvagedWork struct {
	paths        []layeredfs.QualifiedPath
	op           string
	unknownScope bool
	entries      []salvagedEntry
	openedDirs   []openedDir
	// sourceGone says that an earlier salvage already took the source, so its record stands.
	sourceGone bool
}

func (w salvagedWork) close() error {
	return restoreOpenedDirs(w.openedDirs)
}

// preserveInQuarantine keeps the listed work of a view in a quarantine and writes its record.
func preserveInQuarantine(c *Coordinator, rec InterruptedWorkingRecord, list func() (salvagedWork, error)) (*InterruptedWorkingRecord, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	preserved, err := preserveInQuarantineLocked(c, rec, list)
	if errors.Is(err, syscall.ENOSPC) && c.ReleaseSpaceReserve() {
		return preserveInQuarantineLocked(c, rec, list)
	}
	return preserved, err
}

func preserveInQuarantineLocked(c *Coordinator, rec InterruptedWorkingRecord, list func() (salvagedWork, error)) (_ *InterruptedWorkingRecord, err error) {
	work, err := list()
	if err != nil {
		return nil, fmt.Errorf("recovery: salvage working storage of %s: %w", rec.ViewID, err)
	}
	defer func() { err = errors.Join(err, work.close()) }()
	// A record answers for its content. A retried salvage finds the record that already holds
	// everything, and work done since then gets a record of its own.
	id, holding, err := recordHoldingLocked(c, rec.WorkerID, rec.ViewID, work)
	if err != nil || holding != nil {
		return holding, err
	}
	// The record lands last, so a partial quarantine is never reported as preserved.
	quarantineDir := filepath.Join(c.interruptedDir, id)
	staging := quarantineDir + ".staging"
	if err := os.RemoveAll(staging); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return nil, err
	}
	kept, err := retainEntries(c, staging, work)
	if err != nil {
		_ = os.RemoveAll(staging)
		return nil, fmt.Errorf("recovery: salvage working storage of %s: %w", rec.ViewID, err)
	}
	if err := syncStagedTree(staging); err != nil {
		_ = os.RemoveAll(staging)
		return nil, err
	}
	if err := os.Rename(staging, quarantineDir); err != nil {
		_ = os.RemoveAll(staging)
		return nil, err
	}
	rec.FormatVersion, rec.ID, rec.QuarantineDir, rec.CreatedAt = FormatVersion, id, quarantineDir, time.Now().UTC()
	rec.InterruptedOp, rec.AffectedPaths, rec.UnknownScope = work.op, work.paths, work.unknownScope
	if err := upsertInventoryLocked(c, InventoryEntry{
		ID:           "inv-interrupted-" + id,
		Bucket:       BucketInterruptedWorkingData,
		WorkerID:     rec.WorkerID,
		ViewID:       rec.ViewID,
		CheckpointID: rec.BaseCheckpointID,
		Path:         quarantineDir,
		Bytes:        kept,
		PinnedBy:     []string{rec.WorkerID},
	}); err != nil {
		return nil, err
	}
	if err := writeAtomicJSON(c, c.interruptedDir, id+".json", rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// recordHoldingLocked returns the view's record that already holds the work, or the id of the next one.
func recordHoldingLocked(c *Coordinator, workerID, viewID string, work salvagedWork) (string, *InterruptedWorkingRecord, error) {
	base := fmt.Sprintf("intr-%s-%s", workerID, viewID)
	if !filepath.IsLocal(base) || filepath.Base(base) != base {
		return "", nil, ErrCorruptRecoveryMetadata
	}
	entries, err := os.ReadDir(c.interruptedDir)
	if err != nil {
		return "", nil, err
	}
	names := make(map[string]bool, len(entries))
	for _, entry := range entries {
		names[entry.Name()] = true
	}
	var latest *InterruptedWorkingRecord
	var damaged error
	id := base
	for n := 2; names[id] || names[id+".json"]; n++ {
		existing, ok, err := loadInterruptedRecordLocked(c, id)
		if err == nil && ok && existing.ID == id && existing.WorkerID == workerID && existing.ViewID == viewID &&
			existing.QuarantineDir == filepath.Join(c.interruptedDir, id) {
			holds, checkErr := recordHolds(*existing, work)
			if checkErr == nil && holds {
				return "", existing, nil
			}
			latest, err = existing, checkErr
		} else {
			err = errors.Join(ErrCorruptRecoveryMetadata, err)
		}
		// Keep damaged and unindexed copies in place. A new copy can only
		// answer for the bytes still in the source.
		damaged = errors.Join(damaged, err)
		id = fmt.Sprintf("%s.%d", base, n)
	}
	if work.sourceGone && (latest != nil || damaged != nil) {
		return "", latest, damaged
	}
	return id, nil, nil
}

// syncStagedTree flushes every staged directory, so what the record will name survives the
// source being deleted. Its copy flushes a staged file.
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

func salvageBackingDir(backingDir string, knownPaths []layeredfs.QualifiedPath, op string, unknownScope bool) (salvagedWork, error) {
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
	work := salvagedWork{paths: out, op: op, unknownScope: unknownScope, sourceGone: strings.TrimSpace(backingDir) == ""}
	if !work.sourceGone {
		if _, err := os.Lstat(backingDir); errors.Is(err, fs.ErrNotExist) {
			work.sourceGone = true
			return work, nil
		} else if err != nil {
			return salvagedWork{}, err
		}
		entries, opened, err := listTree(backingDir, "backing")
		if err != nil {
			return salvagedWork{}, err
		}
		work.openedDirs = opened
		logDir := filepath.Join("backing", "journal")
		for i := range entries {
			entries[i].hostLog = entries[i].rel == logDir || strings.HasPrefix(entries[i].rel, logDir+string(filepath.Separator))
		}
		work.entries = entries
	}
	if len(out) == 0 && slices.ContainsFunc(work.entries, func(e salvagedEntry) bool { return e.info.Mode().IsRegular() && e.info.Size() > 0 }) {
		work.unknownScope = true
	}
	return work, nil
}

func loadInterruptedRecordLocked(c *Coordinator, id string) (*InterruptedWorkingRecord, bool, error) {
	raw, err := os.ReadFile(filepath.Join(c.interruptedDir, id+".json"))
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

// copyWorkingFile reads a file even if the worker removed its read permission, and leaves its mode as
// it was.
func copyWorkingFile(src, dst string) (written int64, err error) {
	in, closeIn, err := openClosedFile(src)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, closeIn()) }()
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
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rec := range records {
		if rec.ViewID != viewID {
			continue
		}
		if err := os.RemoveAll(rec.QuarantineDir); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(c.interruptedDir, rec.ID+".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	dir, err := os.Open(c.interruptedDir)
	if err != nil {
		return err
	}
	return errors.Join(fssync.File(dir), dir.Close())
}
