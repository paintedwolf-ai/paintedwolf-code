package recovery

import (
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

// RecordCheckpointLanded persists explicit ancestry and target digest facts when a checkpoint promotes to trunk.
func (c *Coordinator) RecordCheckpointLanded(receipt LandingReceipt) error {
	return recordCheckpointLanded(c, receipt)
}

func recordCheckpointLanded(c *Coordinator, receipt LandingReceipt) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if strings.TrimSpace(receipt.CheckpointID) == "" || strings.TrimSpace(receipt.WorkerID) == "" {
		return fmt.Errorf("%w: checkpoint_id and worker_id are required", ErrCorruptRecoveryMetadata)
	}
	receipt.FormatVersion = FormatVersion
	if receipt.LandedAt.IsZero() {
		receipt.LandedAt = time.Now().UTC()
	}
	return writeAtomicJSON(c, c.landingsDir, receipt.CheckpointID+".json", receipt)
}

// LoadLandingReceipt loads the recorded landing receipt for a checkpoint, if present.
func (c *Coordinator) LoadLandingReceipt(checkpointID string) (LandingReceipt, bool, error) {
	return loadLandingReceipt(c, checkpointID)
}

func loadLandingReceipt(c *Coordinator, checkpointID string) (LandingReceipt, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, err := os.ReadFile(filepath.Join(c.landingsDir, checkpointID+".json"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return LandingReceipt{}, false, nil
		}
		return LandingReceipt{}, false, err
	}
	var receipt LandingReceipt
	if err := decodeVersionedJSON(raw, &receipt); err != nil {
		return LandingReceipt{}, false, err
	}
	if receipt.CheckpointID != checkpointID {
		return LandingReceipt{}, false, fmt.Errorf("%w: landing receipt id mismatch", ErrCorruptRecoveryMetadata)
	}
	return receipt, true, nil
}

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

func (c *Coordinator) interruptedWorkerDir(workspace WorkspaceID) string {
	return filepath.Join(c.interruptedDir, interruptedWorkersSubdir, escapeInterruptedSegment(string(workspace)))
}

func (c *Coordinator) interruptedRoundDir(workspace WorkspaceID, round RoundID) string {
	return filepath.Join(c.interruptedWorkerDir(workspace), escapeInterruptedSegment(string(round)))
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
			if expectedWorkspace != "" && rec.WorkerID != string(expectedWorkspace) {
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
		if err := scanRoundDir(c.interruptedRoundDir(workspace, round), workspace, round, true); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	case workspace != "":
		if err := scanWorkspaceDir(c.interruptedWorkerDir(workspace), workspace); err != nil && !errors.Is(err, fs.ErrNotExist) {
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
		return strings.Compare(a.ID, b.ID)
	})
	if len(unreadFiles) > 0 {
		slices.Sort(unreadFiles)
		return out, &UnreadInterruptedRecordsError{Files: unreadFiles, Err: unreadErr}
	}
	return out, nil
}
