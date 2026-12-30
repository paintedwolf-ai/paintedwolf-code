package recovery

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// A sibling may know only the parent, never the child that landed it.
// Each index points into the applied transaction's DroppedPaths. It lives
// with the checkpoint so collection and rollback need no separate sweep.
type foldedDrops map[string][]int

func (c *Coordinator) foldedDrops(id string) (foldedDrops, string, error) {
	path, err := filepath.Abs(filepath.Join(c.cfg.CheckpointStore.RootDir(), "checkpoints", id, "drop-index.json"))
	if err != nil {
		return nil, "", err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return make(foldedDrops), path, nil
	}
	if err != nil {
		return nil, "", err
	}
	var index foldedDrops
	if err := json.Unmarshal(raw, &index); err != nil || len(index) == 0 {
		return nil, "", fmt.Errorf("invalid drop index for %s: %w", id, checkpoint.ErrInvalidManifest)
	}
	return index, path, nil
}

func (c *Coordinator) indexFoldedDrops(tx *checkpoint.Transaction, plan *StackedPromotionPlan, rec *checkpoint.PromotionJournalRecord) error {
	if len(rec.DroppedPaths) == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	positions := make(map[layeredfs.QualifiedPath]int, len(rec.DroppedPaths))
	for i, path := range rec.DroppedPaths {
		positions[path] = i
	}
	for _, id := range plan.UnlandedAncestors {
		state := plan.ancestorStates[id]
		var offsets []int
		for _, entry := range plan.chainManifests[id].Entries {
			if i, ok := positions[entry.Path]; ok && (!state.landed || state.undone[entry.Path]) {
				offsets = append(offsets, i)
			}
		}
		if len(offsets) == 0 {
			continue
		}
		index, file, err := c.foldedDrops(id)
		if err != nil {
			return err
		}
		if err := tx.JoinRecords(file); err != nil {
			return err
		}
		index[rec.TransactionID] = offsets
		if err := writeAtomicJSON(c, filepath.Dir(file), filepath.Base(file), index); err != nil {
			return err
		}
	}
	return nil
}

func (c *Coordinator) loadCheckpointDroppedPaths(id string) (map[layeredfs.QualifiedPath]bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	store := c.cfg.CheckpointStore
	if store == nil {
		return nil, fmt.Errorf("recovery: checkpoint store is required")
	}
	rec, found, err := store.LoadPromotionRecord("tx-" + id)
	if err != nil {
		return nil, fmt.Errorf("read promotion record for %s: %w", id, err)
	}
	dropped := make(map[layeredfs.QualifiedPath]bool)
	if found && rec.State == checkpoint.PromotionStateApplied {
		for _, p := range rec.DroppedPaths {
			dropped[p] = true
		}
	}
	index, _, err := c.foldedDrops(id)
	if err != nil {
		return nil, err
	}
	for tx, offsets := range index {
		rec, found, err := store.LoadPromotionRecord(tx)
		if err != nil {
			return nil, err
		}
		if !found || rec.TransactionID != tx || rec.State != checkpoint.PromotionStateApplied || len(offsets) == 0 {
			return nil, fmt.Errorf("missing applied promotion %s for %s", tx, id)
		}
		for _, i := range offsets {
			if i < 0 || i >= len(rec.DroppedPaths) {
				return nil, fmt.Errorf("invalid drop offset for %s in %s", id, tx)
			}
			dropped[rec.DroppedPaths[i]] = true
		}
	}
	return dropped, nil
}
