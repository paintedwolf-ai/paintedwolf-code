package workspace

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

type metadataUse uint8

const (
	disposeMetadata metadataUse = iota
	replaceMetadata
	mirrorMetadata
)

// Remember only that a warning was delivered. Every operation inspects
// the directory afresh under its provision lock.
var reportedMetadata sync.Map

type metadataResult uint8

const (
	metadataGone metadataResult = iota
	metadataKept
	metadataUnchanged
)

func reportMetadataOnce(ctx context.Context, dir string, err error) metadataResult {
	if _, reported := reportedMetadata.LoadOrStore(dir, struct{}{}); !reported {
		slog.WarnContext(ctx, "retaining worker metadata", "path", dir, "error", err)
		return metadataKept
	}
	return metadataUnchanged
}

// Inspect the whole directory before releasing the journal or its backing.
// The record remains until every other entry is gone, including after a stop.
func removeBranchMetadata(ctx context.Context, root string, use metadataUse, release func() error) (metadataResult, error) {
	dir := enginepaths.MetaDirForBranchRoot(root)
	entries, err := metadataEntries(dir, use)
	if err != nil {
		if use == replaceMetadata || !errors.Is(err, ErrBranchRetained) {
			return metadataKept, err
		}
		return reportMetadataOnce(ctx, dir, err), nil
	}
	if use == replaceMetadata {
		// Reconstruction replaces the record atomically. Keep its roots
		// and ordered parents until the next preparation is durable.
		if len(entries) == 0 || entries[len(entries)-1].Name() != enginepaths.WorkerRecord.Name() {
			return metadataKept, ErrBranchRetained
		}
		entries = entries[:len(entries)-1]
	}
	if release != nil {
		if err := release(); err != nil {
			return metadataKept, err
		}
	}
	if entries == nil {
		return metadataGone, nil
	}
	parent, err := os.OpenRoot(dir)
	if err != nil {
		return metadataKept, err
	}
	defer func() { _ = parent.Close() }()
	for _, entry := range entries {
		if entry.Name() == enginepaths.WorkerRemoving.Name() {
			err = parent.Remove(entry.Name())
		} else if entry.IsDir() {
			err = parent.RemoveAll(entry.Name())
		} else {
			err = parent.Remove(entry.Name())
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return metadataKept, err
		}
	}
	if use == replaceMetadata {
		return metadataUnchanged, nil
	}
	if err := os.Remove(dir); err != nil {
		return metadataKept, err
	}
	return metadataGone, nil
}

func metadataEntries(dir string, use metadataUse) ([]os.DirEntry, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: %s", ErrBranchRetained, dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var record os.DirEntry
	needsRecord := false
	others := make([]os.DirEntry, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		target := fseffect.StagingTarget(name)
		if target == "" {
			target = name
		}
		part, ok := enginepaths.WorkerMetadataAt(target, entry.IsDir())
		if !ok || !entry.IsDir() && !entry.Type().IsRegular() || use == mirrorMetadata && part != enginepaths.WorkerRecord {
			return nil, fmt.Errorf("%w: unexpected metadata at %s", ErrBranchRetained, filepath.Join(dir, name))
		}
		if target != name {
			active, err := fseffect.IsStagingAt(name, func() (string, error) {
				return fspath.EntryIdentity(dir + string(os.PathSeparator) + ".")
			})
			if err != nil {
				return nil, err
			}
			if entry.IsDir() || active {
				return nil, fmt.Errorf("%w: staging entry %s", ErrBranchRetained, filepath.Join(dir, name))
			}
		} else if part != enginepaths.WorkerLastUse {
			needsRecord = true
		}
		if part == enginepaths.WorkerRecord && name == target {
			record = entry
		} else {
			others = append(others, entry)
		}
	}
	if record != nil {
		return append(others, record), nil
	}
	if needsRecord {
		return nil, fmt.Errorf("%w: no worker record in %s", ErrBranchRetained, dir)
	}
	return others, nil
}
