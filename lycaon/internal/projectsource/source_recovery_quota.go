package projectsource

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourceeffect"
)

// A name alone cannot establish a quota charge. Keep the measured object
// open through the walk, then confirm it still occupies the receipt's path.
func measureEntryAllocation(ctx context.Context, trash *sourceTrashRecovery, memory sourceeffect.Memory) (bytes int64, known bool, err error) {
	receipt := trash.Receipt
	if !receipt.ValidForHost() {
		return 0, false, nil
	}
	entry, err := fspath.OpenAllocationEntry(receipt.Path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errors.ErrUnsupported) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer func() { err = errors.Join(err, entry.Close()) }()
	identity, err := fspath.FileIdentity(entry)
	if err != nil || !fspath.SameEntryAcrossRestart(receipt.Identity, identity) {
		return 0, false, err
	}
	info, err := entry.Stat()
	if err != nil {
		return 0, false, err
	}
	if !info.IsDir() {
		size := fspath.EntryAllocation(info)
		bytes, known = size.Bytes, size.Known
	} else {
		root, openErr := os.OpenRoot(receipt.Path)
		if openErr != nil {
			return 0, false, openErr
		}
		defer func() { err = errors.Join(err, root.Close()) }()
		opened, statErr := root.Stat(".")
		if statErr != nil || !os.SameFile(info, opened) {
			return 0, false, statErr
		}
		allocation := sourceTreeAllocation{known: true, memory: memory}
		err = walkSourceTree(ctx, root, ".", memory, func(_ string, info os.FileInfo) error {
			return allocation.observe(ctx, info)
		})
		if err := errors.Join(err, allocation.close()); err != nil {
			return 0, false, err
		}
		bytes, known = allocation.bytes, allocation.known
	}
	current, err := fspath.EntryIdentity(receipt.Path)
	if err != nil || current != identity {
		return 0, false, err
	}
	return bytes, known, nil
}

// recoveryEvictions selects the oldest measured copies until known usage
// fits the quota. An unmeasured entry neither contributes nor qualifies.
func recoveryEvictions(entries []*sourceHistoryEntry, measured map[string]int64, quota int64) map[string]bool {
	var total int64
	for _, entry := range entries {
		if bytes, ok := measured[entry.ID]; ok {
			total = addSatInt64(total, bytes)
		} else {
			total = addSatInt64(total, retainedRecoveryBytes(recoveryUsage(entry.UndoPlan), recoveryUsage(entry.RedoPlan)))
		}
	}
	evict := make(map[string]bool)
	for _, entry := range entries {
		if total <= quota {
			break
		}
		if bytes := measured[entry.ID]; bytes > 0 {
			evict[entry.ID] = true
			total -= bytes
		}
	}
	return evict
}

type recoveryPass struct {
	held       map[string]bool
	absent     map[string]bool
	unsettled  map[string]bool
	reclaiming map[string]bool
	err        error
}

func (p *recoveryPass) hold(projectID, id string, err error) {
	if p.held == nil {
		p.held = make(map[string]bool)
	}
	p.held[projectID] = true
	p.err = errors.Join(p.err, fmt.Errorf("recovery record %s in project %s: %w", id, projectID, err))
}

// The lifecycle lock keeps captures and history transitions out of this
// pass. Only hold the memory store lock while writing back its decisions.
func (p *recoveryPass) applyQuota(ctx context.Context, history *SourceHistory, entries []*sourceHistoryEntry) (map[string]bool, error) {
	memory, err := newSourceOperationMemory()
	if err != nil {
		return nil, err
	}
	projects := make(map[string][]*sourceHistoryEntry)
	for _, entry := range entries {
		if !p.held[entry.ProjectID] {
			projects[entry.ProjectID] = append(projects[entry.ProjectID], entry)
		}
	}
	quota := history.recoveryQuotaBytes()
	live := make(map[string]bool)
	for _, group := range projects {
		sort.Slice(group, func(i, j int) bool { return group[i].Seq < group[j].Seq })
		measured := make(map[string]int64)
		for _, entry := range group {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !p.active(entry) {
				continue
			}
			bytes, known, err := measureEntryAllocation(ctx, entry.UndoPlan.NativeTrash, memory)
			if err != nil {
				p.err = errors.Join(p.err, fmt.Errorf("measure recovery copy %s: %w", entry.ID, err))
			} else if known {
				measured[entry.ID] = bytes
			}
		}
		evict := recoveryEvictions(group, measured, quota)
		for _, entry := range group {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !p.active(entry) {
				continue
			}
			trash := entry.UndoPlan.NativeTrash
			if !evict[entry.ID] && trash.Receipt.Path != "" {
				live[filepath.Clean(trash.Receipt.Path)] = true
			}
			bytes, known := measured[entry.ID]
			if trash.Reclaiming == evict[entry.ID] && trash.SizeMeasured == known && trash.AllocatedBytes == bytes {
				continue
			}
			if history.db == nil {
				history.stateMu.Lock()
			}
			trash.AllocatedBytes, trash.SizeMeasured = bytes, known
			trash.Reclaiming = evict[entry.ID]
			syncMovedAsideTrashPlans(&entry.UndoPlan, &entry.RedoPlan)
			if history.db == nil {
				history.stateMu.Unlock()
			} else if err := persistHistoryTrashState(ctx, history.db, entry); err != nil {
				return nil, err
			}
		}
	}
	return live, nil
}
