package recovery

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

func (c *Coordinator) loadCheckpointDroppedPaths(checkpointID string) (map[layeredfs.QualifiedPath]bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cfg.CheckpointStore == nil {
		return nil, fmt.Errorf("recovery: checkpoint store is required")
	}
	promRec, hasProm, pErr := c.cfg.CheckpointStore.LoadPromotionRecord("tx-" + checkpointID)
	if pErr != nil {
		return nil, fmt.Errorf("read promotion record for %s: %w", checkpointID, pErr)
	}
	if !hasProm || promRec.State != checkpoint.PromotionStateApplied || len(promRec.DroppedPaths) == 0 {
		return nil, nil
	}
	dropped := make(map[layeredfs.QualifiedPath]bool, len(promRec.DroppedPaths))
	for _, p := range promRec.DroppedPaths {
		dropped[p] = true
	}
	return dropped, nil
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

// ListInterruptedRecords loads all salvaged InterruptedWorkingRecords for workerID.
func (c *Coordinator) ListInterruptedRecords(workerID string) ([]InterruptedWorkingRecord, error) {
	return listInterruptedRecords(c, workerID)
}

func listInterruptedRecords(c *Coordinator, workerID string) ([]InterruptedWorkingRecord, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, err := os.ReadDir(c.interruptedDir)
	if err != nil {
		return nil, err
	}
	var out []InterruptedWorkingRecord
	for _, d := range entries {
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(c.interruptedDir, d.Name()))
		if err != nil {
			return nil, err
		}
		var rec InterruptedWorkingRecord
		if err := decodeVersionedJSON(raw, &rec); err != nil {
			return nil, err
		}
		if workerID == "" || rec.WorkerID == workerID {
			out = append(out, rec)
		}
	}
	slices.SortFunc(out, func(a, b InterruptedWorkingRecord) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), strings.Compare(a.ID, b.ID))
	})
	return out, nil
}
