package scan

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
)

// ReconcileSpills removes spilled results and kept chunks whose scan was
// deleted. Spills live under each project's host data tree, keyed by
// scan id; deleting a scan releases them, and this removes the bytes. It traverses via os.Root without following symlinks and removes only
// known scan-spill artifacts. It returns how many entries it removed.
func ReconcileSpills(ctx context.Context, dataDir string, store *SQLStore) (int, error) {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" || store == nil {
		return 0, nil
	}
	ids, err := store.tx.queries.ReleasedFiles(ctx, db.ReleasedScan)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	released := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		released[id] = struct{}{}
	}
	removed, err := removeSpills(ctx, dataDir, released)
	if err != nil {
		return removed, err
	}
	return removed, store.tx.queries.ForgetReleased(ctx, db.ReleasedScan, ids)
}

func removeSpills(ctx context.Context, dataDir string, released map[string]struct{}) (int, error) {
	projectsRoot, err := os.OpenRoot(filepath.Join(dataDir, project.HostProjectsDirName))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = projectsRoot.Close() }()

	projectsDir, err := projectsRoot.Open(".")
	if err != nil {
		return 0, err
	}
	projects, err := projectsDir.ReadDir(-1)
	_ = projectsDir.Close()
	if err != nil {
		return 0, err
	}

	removed := 0
	var errs []error
	for _, projectEntry := range projects {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		if projectEntry.Type()&os.ModeSymlink != 0 || !projectEntry.IsDir() {
			continue
		}
		projectRoot, err := projectsRoot.OpenRoot(projectEntry.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		n, projectErr := removeProjectSpills(ctx, projectRoot, released)
		if projectErr == nil && project.IsPathKeyedHostDataDirName(projectEntry.Name()) {
			_ = projectRoot.Remove(ScanResultSpillDir)
		}
		_ = projectRoot.Close()
		if projectErr == nil && project.IsPathKeyedHostDataDirName(projectEntry.Name()) {
			_ = projectsRoot.Remove(projectEntry.Name())
		}
		removed += n
		if projectErr != nil {
			errs = append(errs, projectErr)
		}
	}
	return removed, errors.Join(errs...)
}

func removeProjectSpills(ctx context.Context, projectRoot *os.Root, released map[string]struct{}) (int, error) {
	info, err := projectRoot.Lstat(ScanResultSpillDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return 0, nil
	}
	spillRoot, err := projectRoot.OpenRoot(ScanResultSpillDir)
	if err != nil {
		return 0, err
	}
	defer func() { _ = spillRoot.Close() }()

	spillDir, err := spillRoot.Open(".")
	if err != nil {
		return 0, err
	}
	entries, err := spillDir.ReadDir(-1)
	_ = spillDir.Close()
	if err != nil {
		return 0, err
	}

	removed := 0
	var errs []error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		name := entry.Name()
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		switch {
		case entry.Type().IsRegular() && strings.HasSuffix(name, ".json"):
			if _, ok := released[strings.TrimSuffix(name, ".json")]; !ok {
				continue
			}
			if err := spillRoot.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
				continue
			}
			removed++
		case entry.IsDir():
			if !isKnownScanSpillSubdir(spillRoot, name) {
				continue
			}
			if _, ok := released[name]; !ok {
				continue
			}
			if err := spillRoot.RemoveAll(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
				continue
			}
			removed++
		}
	}
	return removed, errors.Join(errs...)
}

// legacyChunkSpillDir is the pre-v2 chunk subdirectory name still accepted
// during orphan spill cleanup.
const legacyChunkSpillDir = "chunks"

// isKnownScanSpillSubdir reports whether a subdirectory under scan-results
// contains only known scan execution artifact directories (chunks-v2, legacy
// chunks, or base-* staging) and no symlinks, plain files, or unrelated entries.
func isKnownScanSpillSubdir(spillRoot *os.Root, name string) bool {
	sub, err := spillRoot.OpenRoot(name)
	if err != nil {
		return false
	}
	defer func() { _ = sub.Close() }()
	d, err := sub.Open(".")
	if err != nil {
		return false
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
			return false
		}
		n := e.Name()
		if n != ScanChunkSpillDir && n != legacyChunkSpillDir && !isBaseStagingDirName(n) {
			return false
		}
	}
	return true
}

// isBaseStagingDirName matches directories created by os.MkdirTemp(parent, "base-*"),
// which appends ASCII digits after "base-".
func isBaseStagingDirName(name string) bool {
	suffix, ok := strings.CutPrefix(name, "base-")
	if !ok || len(suffix) == 0 {
		return false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return false
		}
	}
	return true
}
