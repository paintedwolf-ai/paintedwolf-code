package recovery

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// LoadInventory reads and validates the local-data inventory across all three buckets.
func (c *Coordinator) LoadInventory() (LocalDataInventory, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return loadInventoryLocked(c)
}

func loadInventoryLocked(c *Coordinator) (LocalDataInventory, error) {
	raw, err := os.ReadFile(c.inventoryPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return LocalDataInventory{FormatVersion: FormatVersion, UpdatedAt: time.Now().UTC()}, nil
		}
		return LocalDataInventory{}, err
	}
	var inv LocalDataInventory
	if err := decodeVersionedJSON(raw, &inv); err != nil {
		return LocalDataInventory{}, err
	}
	return inv, nil
}

// UpsertInventoryEntry inserts or updates one entry in the categorized local-data inventory.
func (c *Coordinator) UpsertInventoryEntry(entry InventoryEntry) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return upsertInventoryLocked(c, entry)
}

func upsertInventoryLocked(c *Coordinator, entry InventoryEntry) error {
	inv, err := loadInventoryLocked(c)
	if err != nil {
		return err
	}
	entry.UpdatedAt = time.Now().UTC()
	replaced := false
	for i := range inv.Entries {
		if inv.Entries[i].ID == entry.ID {
			inv.Entries[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		inv.Entries = append(inv.Entries, entry)
	}
	inv.FormatVersion = FormatVersion
	inv.UpdatedAt = entry.UpdatedAt
	return writeAtomicJSON(c, c.cfg.RootDir, "inventory.json", inv)
}

// RemoveInventoryEntry removes an entry by ID from the local-data inventory.
func (c *Coordinator) RemoveInventoryEntry(id string) error {
	return removeInventoryEntry(c, id)
}

func removeInventoryEntry(c *Coordinator, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	inv, err := loadInventoryLocked(c)
	if err != nil {
		return err
	}
	filtered := inv.Entries[:0]
	for _, e := range inv.Entries {
		if e.ID != id {
			filtered = append(filtered, e)
		}
	}
	inv.Entries = filtered
	inv.UpdatedAt = time.Now().UTC()
	return writeAtomicJSON(c, c.cfg.RootDir, "inventory.json", inv)
}

func checkpointInventoryID(checkpointID string) string { return "inv-checkpoint-" + checkpointID }

// forgetCollectedCheckpoints drops the inventory entries of checkpoints outside referenced.
func forgetCollectedCheckpoints(c *Coordinator, referenced map[string]bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	inv, err := loadInventoryLocked(c)
	if err != nil {
		return err
	}
	kept := slices.DeleteFunc(slices.Clone(inv.Entries), func(e InventoryEntry) bool {
		return e.ID == checkpointInventoryID(e.CheckpointID) && !referenced[e.CheckpointID]
	})
	if len(kept) == len(inv.Entries) {
		return nil
	}
	inv.Entries, inv.UpdatedAt = kept, time.Now().UTC()
	return writeAtomicJSON(c, c.cfg.RootDir, "inventory.json", inv)
}

const interruptedWorkersSubdir = "workers"

// UnreadInterruptedRecordsError reports interrupted record files that could
// not be read alongside any readable records returned by ListInterruptedRecords.
type UnreadInterruptedRecordsError struct {
	Files []string
	Err   error
}

func (e *UnreadInterruptedRecordsError) Error() string {
	return fmt.Sprintf("unreadable interrupted records (%s): %v", strings.Join(e.Files, ", "), e.Err)
}

func (e *UnreadInterruptedRecordsError) Unwrap() error { return e.Err }

func escapeInterruptedSegment(raw string) string {
	name := url.PathEscape(raw)
	switch name {
	case "", ".":
		return "%2E"
	case "..":
		return "%2E%2E"
	}
	return name
}

func interruptedWorkerDir(c *Coordinator, workspace WorkspaceID) string {
	return filepath.Join(c.interruptedDir, interruptedWorkersSubdir, escapeInterruptedSegment(string(workspace)))
}

func interruptedRoundDir(c *Coordinator, workspace WorkspaceID, round RoundID) string {
	return filepath.Join(interruptedWorkerDir(c, workspace), escapeInterruptedSegment(string(round)))
}

// ListInterruptedRecords loads all salvaged InterruptedWorkingRecords for workerID across all rounds.
// Readable records are returned even when other records for this worker cannot
// be read; in that case the error is an *UnreadInterruptedRecordsError.
func (c *Coordinator) ListInterruptedRecords(workerID string) ([]InterruptedWorkingRecord, error) {
	return listInterruptedRecords(c, WorkspaceID(workerID), "", false)
}

// ListInterruptedRecordsForRound loads all salvaged InterruptedWorkingRecords belonging to
// (workspace, round) without opening records of any other round or workspace.
func (c *Coordinator) ListInterruptedRecordsForRound(workspace WorkspaceID, round RoundID) ([]InterruptedWorkingRecord, error) {
	if strings.TrimSpace(string(workspace)) == "" || strings.TrimSpace(string(round)) == "" {
		return nil, nil
	}
	return listInterruptedRecords(c, workspace, round, true)
}

func listInterruptedRecords(c *Coordinator, workspace WorkspaceID, round RoundID, filterRound bool) ([]InterruptedWorkingRecord, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []InterruptedWorkingRecord
	var unreadFiles []string
	var unreadErr error

	scanRoundDir := func(dir string, expectedWorkspace WorkspaceID, expectedRound RoundID, checkRound bool) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, d := range entries {
			if d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
				continue
			}
			full := filepath.Join(dir, d.Name())
			raw, readErr := os.ReadFile(full)
			if readErr != nil {
				unreadFiles = append(unreadFiles, d.Name())
				unreadErr = errors.Join(unreadErr, readErr)
				continue
			}
			var rec InterruptedWorkingRecord
			if decErr := decodeVersionedJSON(raw, &rec); decErr != nil {
				unreadFiles = append(unreadFiles, d.Name())
				unreadErr = errors.Join(unreadErr, decErr)
				continue
			}
			if rec.ID+".json" != d.Name() || rec.QuarantineDir != filepath.Join(dir, rec.ID) ||
				dir != interruptedRoundDir(c, WorkspaceID(rec.WorkerID), rec.RoundID) ||
				expectedWorkspace != "" && rec.WorkerID != string(expectedWorkspace) {
				unreadFiles = append(unreadFiles, d.Name())
				unreadErr = errors.Join(unreadErr, fmt.Errorf("%w: interrupted record worker mismatch", ErrCorruptRecoveryMetadata))
				continue
			}
			if checkRound && rec.RoundID != expectedRound {
				unreadFiles = append(unreadFiles, d.Name())
				unreadErr = errors.Join(unreadErr, fmt.Errorf("%w: interrupted record round mismatch", ErrCorruptRecoveryMetadata))
				continue
			}
			out = append(out, rec)
		}
		return nil
	}

	scanWorkspaceDir := func(wsDir string, expectedWorkspace WorkspaceID) error {
		roundDirs, err := os.ReadDir(wsDir)
		if err != nil {
			return err
		}
		for _, rd := range roundDirs {
			if !rd.IsDir() {
				continue
			}
			if err := scanRoundDir(filepath.Join(wsDir, rd.Name()), expectedWorkspace, "", false); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	}

	workersRoot := filepath.Join(c.interruptedDir, interruptedWorkersSubdir)
	switch {
	case filterRound:
		if err := scanRoundDir(interruptedRoundDir(c, workspace, round), workspace, round, true); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	case workspace != "":
		if err := scanWorkspaceDir(interruptedWorkerDir(c, workspace), workspace); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	default:
		wsDirs, err := os.ReadDir(workersRoot)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		for _, d := range wsDirs {
			if !d.IsDir() {
				continue
			}
			if err := scanWorkspaceDir(filepath.Join(workersRoot, d.Name()), ""); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
		}
	}
	slices.SortFunc(out, func(a, b InterruptedWorkingRecord) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), strings.Compare(a.ID, b.ID))
	})
	if len(unreadFiles) > 0 {
		slices.Sort(unreadFiles)
		return out, &UnreadInterruptedRecordsError{Files: unreadFiles, Err: unreadErr}
	}
	return out, nil
}
