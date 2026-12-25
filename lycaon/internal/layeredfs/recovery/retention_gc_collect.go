package recovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// CollectGarbage removes every checkpoint with its records, blob and private Git object that no claim or worker
// journal references, directly or through a referenced checkpoint's parents. A record it cannot read
// may reference any checkpoint, so then no checkpoint or blob is removed and the error names the record.
func (c *Coordinator) CollectGarbage(ctx context.Context) (*GarbageCollectionReport, error) {
	return collectGarbage(ctx, c)
}

func collectGarbage(ctx context.Context, c *Coordinator) (*GarbageCollectionReport, error) {
	report := &GarbageCollectionReport{}
	refs, err := collectReferences(c)
	if err == nil {
		kept, listedOK, cpErr := collectCheckpoints(c, refs.checkpoints, report)
		var expandErr error
		if len(kept) > 0 {
			expandErr = expandCheckpointReferences(c, refs, kept)
		}
		report.RetainedCheckpoints = slices.Sorted(maps.Keys(refs.checkpoints))
		report.RetainedBlobs = slices.Sorted(maps.Keys(refs.blobs))
		err = errors.Join(cpErr, expandErr)
		if listedOK && expandErr == nil {
			err = errors.Join(
				err,
				collectBlobs(c, refs.blobs, report),
				forgetCollectedCheckpoints(c, refs.checkpoints),
				collectLandingReceipts(c, refs.checkpoints),
			)
		}
	}
	if c.cfg.GitStore != nil {
		collected, gitErr := c.cfg.GitStore.CollectGarbage(ctx)
		report.CollectedGitObjects = collected
		err = errors.Join(err, gitErr)
	}
	return report, err
}

func collectCheckpoints(c *Coordinator, referenced map[string]bool, report *GarbageCollectionReport) ([]string, bool, error) {
	var errs []error
	if err := c.cfg.CheckpointStore.FinishPendingRemovals(); err != nil {
		errs = append(errs, err)
	}
	stored, err := c.cfg.CheckpointStore.CheckpointIDs()
	if err != nil {
		return nil, false, errors.Join(append(errs, err)...)
	}
	unreferenced := make(map[string]bool)
	for _, id := range stored {
		if !referenced[id] {
			unreferenced[id] = true
		}
	}
	parents := make(map[string][]string, len(unreferenced))
	childCount := make(map[string]int, len(unreferenced))
	for id := range unreferenced {
		m, rErr := c.cfg.CheckpointStore.ReadManifest(id)
		if rErr != nil {
			if errors.Is(rErr, checkpoint.ErrCheckpointNotFound) {
				continue
			}
			return nil, false, fmt.Errorf("read manifest of checkpoint %s: %w", id, rErr)
		}
		for _, p := range m.ParentCheckpoints {
			if unreferenced[p] && p != id {
				parents[id] = append(parents[id], p)
				childCount[p]++
			}
		}
	}
	var ready []string
	for id := range unreferenced {
		if childCount[id] == 0 {
			ready = append(ready, id)
		}
	}
	slices.Sort(ready)
	removed := make(map[string]bool, len(unreferenced))
	for len(ready) > 0 {
		id := ready[0]
		ready = ready[1:]
		if err := c.cfg.CheckpointStore.RemoveCheckpoint(id); err != nil {
			errs = append(errs, err)
			if live, statErr := c.cfg.CheckpointStore.HasCheckpoint(id); statErr == nil && !live {
				removed[id] = true
			}
			continue
		}
		removed[id] = true
		report.CollectedCheckpoints = append(report.CollectedCheckpoints, id)
		for _, p := range parents[id] {
			childCount[p]--
			if childCount[p] == 0 {
				ready = append(ready, p)
				slices.Sort(ready)
			}
		}
	}
	var kept []string
	for id := range unreferenced {
		if !removed[id] {
			kept = append(kept, id)
		}
	}
	slices.Sort(kept)
	return kept, true, errors.Join(errs...)
}

func collectBlobs(c *Coordinator, referenced map[string]bool, report *GarbageCollectionReport) error {
	blobsDir := filepath.Join(c.cfg.CheckpointStore.RootDir(), "blobs")
	entries, err := os.ReadDir(blobsDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range entries {
		if d.IsDir() || referenced[d.Name()] {
			continue
		}
		if err := os.Remove(filepath.Join(blobsDir, d.Name())); err != nil {
			errs = append(errs, err)
			continue
		}
		report.CollectedBlobs = append(report.CollectedBlobs, d.Name())
	}
	return errors.Join(errs...)
}

// collectLandingReceipts removes the landing receipts of unreferenced checkpoints. Only the promotion
// of a child, which references its parents, reads one.
func collectLandingReceipts(c *Coordinator, referenced map[string]bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, err := os.ReadDir(c.landingsDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range entries {
		if id, ok := strings.CutSuffix(d.Name(), ".json"); ok && !referenced[id] {
			errs = append(errs, os.Remove(filepath.Join(c.landingsDir, d.Name())))
		}
	}
	return errors.Join(errs...)
}

type references struct {
	checkpoints map[string]bool
	blobs       map[string]bool
}

func (r *references) addBlobs(shas ...string) {
	for _, sha := range shas {
		if sha != "" {
			r.blobs[sha] = true
		}
	}
}

func collectReferences(c *Coordinator) (*references, error) {
	refs := &references{checkpoints: make(map[string]bool), blobs: make(map[string]bool)}
	claims, err := c.ListClaims()
	if err != nil {
		return nil, fmt.Errorf("read retention claims: %w", err)
	}
	var queue []string
	for _, cl := range claims {
		queue = append(queue, cl.CheckpointIDs...)
		refs.addBlobs(cl.Blobs...)
	}
	fromJournals, err := journalCheckpoints(c)
	if err != nil {
		return nil, err
	}
	queue = append(queue, fromJournals...)

	if err := expandCheckpointReferences(c, refs, queue); err != nil {
		return nil, err
	}
	return refs, nil
}

func expandCheckpointReferences(c *Coordinator, refs *references, seeds []string) error {
	queue := append([]string(nil), seeds...)
	var errs []error
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if id == "" || refs.checkpoints[id] {
			continue
		}
		refs.checkpoints[id] = true
		rec, err := c.cfg.CheckpointStore.LoadRetentionRecord(id)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("read retention record of checkpoint %s: %w", id, err))
		}
		refs.addBlobs(rec.Blobs...)
		m, err := c.cfg.CheckpointStore.ReadManifest(id)
		if err != nil && !errors.Is(err, checkpoint.ErrCheckpointNotFound) {
			errs = append(errs, fmt.Errorf("read manifest of checkpoint %s: %w", id, err))
		}
		collectManifestBlobs(m, refs.blobs)
		queue = append(queue, m.ParentCheckpoints...)
	}
	return errors.Join(errs...)
}

// journalCheckpoints returns the checkpoints worker journals name.
func journalCheckpoints(c *Coordinator) ([]string, error) {
	entries, err := os.ReadDir(c.journalsDir)
	if err != nil {
		return nil, err
	}
	var ids []string
	var errs []error
	for _, d := range entries {
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			continue
		}
		workerID := strings.TrimSuffix(d.Name(), ".json")
		j, err := c.LoadWorkerJournal(workerID)
		if err != nil {
			errs = append(errs, fmt.Errorf("read journal of worker %s: %w", workerID, err))
			continue
		}
		ids = append(append(ids, j.LastPublishedCheckpointID), j.ParentCheckpointIDs...)
	}
	return ids, errors.Join(errs...)
}

func collectManifestBlobs(m checkpoint.Manifest, refBlobs map[string]bool) {
	for _, e := range m.Entries {
		if e.Final.SHA256 != "" {
			refBlobs[e.Final.SHA256] = true
		}
		if e.Base.SHA256 != "" {
			refBlobs[e.Base.SHA256] = true
		}
		for _, cb := range e.CandidateBases {
			if cb.SHA256 != "" {
				refBlobs[cb.SHA256] = true
			}
		}
	}
}

func hasUnsealedMutationsBeyondCheckpoint(backingDir string, m checkpoint.Manifest) bool {
	if strings.TrimSpace(backingDir) == "" {
		return false
	}
	byPath := make(map[layeredfs.QualifiedPath]checkpoint.ManifestEntry, len(m.Entries))
	manifestSHAs := make(map[string]bool, len(m.Entries))
	for _, e := range m.Entries {
		byPath[e.Path] = e
		if e.Final.SHA256 != "" {
			manifestSHAs[e.Final.SHA256] = true
		}
	}

	if entries, rErr := os.ReadDir(filepath.Join(backingDir, "working")); rErr == nil {
		for _, d := range entries {
			if d.IsDir() {
				continue
			}
			raw, fErr := os.ReadFile(filepath.Join(backingDir, "working", d.Name()))
			if fErr != nil {
				return true
			}
			sum := sha256.Sum256(raw)
			sha := hex.EncodeToString(sum[:])
			if !manifestSHAs[sha] {
				return true
			}
		}
	}

	raw, err := os.ReadFile(filepath.Join(backingDir, "journal", "journal.json"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return dirSizeBytes(filepath.Join(backingDir, "working")) > 0 && len(m.Entries) == 0
		}
		return true
	}
	snap, err := layeredfs.ParseJournalSnapshot(raw)
	if err != nil {
		return true
	}
	for _, ch := range snap.Changes {
		if !ch.LogicalChange {
			continue
		}
		e, ok := byPath[ch.Path]
		if !ok {
			return true
		}
		if ch.Deleted != e.Deleted || ch.Kind != e.Kind {
			return true
		}
		if !ch.Deleted && ch.Kind == layeredfs.EntryRegular && ch.Final.SHA256 != "" && ch.Final.SHA256 != e.Final.SHA256 {
			return true
		}
	}
	return false
}

func dirSizeBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, iErr := d.Info(); iErr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func clearDirEntries(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, d := range entries {
		if err := os.RemoveAll(filepath.Join(dir, d.Name())); err != nil {
			return err
		}
	}
	return nil
}
