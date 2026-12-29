package workspacebaseline

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
)

type restoreEntry struct {
	Entry
	rel string
}

type resultEntry struct {
	restoreEntry
	base *File
}

// Read the sparse overlay first. Its ancestor decisions apply equally to
// old saved content and to baseline files for which no change was recorded.
func resultPlan(ctx context.Context, baseline, overlay *Reader, roots []projectroot.RootRef, unchanged func(restoreEntry)) ([]resultEntry, error) {
	var changes []restoreEntry
	if overlay != nil {
		err := overlay.EachIdentity(ctx, roots, func(e Entry) error {
			row, err := locateEntry(roots, e)
			if err != nil {
				return err
			}
			changes = append(changes, row)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return resolveEntries(ctx, roots, changes, func(visit func(Entry) error) error { return baseline.EachIdentity(ctx, roots, visit) }, unchanged)
}

func locateEntry(roots []projectroot.RootRef, e Entry) (restoreEntry, error) {
	base, rel, err := branchLocationAt(roots, ".", e.RootID, e.ScopeRel)
	if err != nil {
		return restoreEntry{}, err
	}
	name := filepath.Join(base, rel)
	if !filepath.IsLocal(name) || name == "." || filepath.Clean(rel) != rel || rel == "." {
		return restoreEntry{}, fmt.Errorf("invalid branch entry %q", name)
	}
	return restoreEntry{Entry: e, rel: name}, nil
}

func resolveEntries(ctx context.Context, roots []projectroot.RootRef, changes []restoreEntry, baseline func(func(Entry) error) error, unchanged func(restoreEntry)) ([]resultEntry, error) {
	plan := make(map[string]*resultEntry, len(changes))
	for _, row := range changes {
		if plan[row.rel] != nil {
			return nil, fmt.Errorf("duplicate branch entry %q", row.rel)
		}
		plan[row.rel] = &resultEntry{restoreEntry: row}
	}
	// A row below a replacement may itself look like a replacement.
	// Always choose the outermost one, regardless of insertion order.
	replacement := func(name string) *resultEntry {
		var found *resultEntry
		for p := filepath.Dir(name); p != "."; p = filepath.Dir(p) {
			if e := plan[p]; e != nil && !e.File.Deleted && !os.FileMode(e.File.Mode).IsDir() {
				found = e
			}
		}
		return found
	}
	for _, row := range changes {
		if replacement(row.rel) != nil {
			if !row.File.Deleted {
				slog.WarnContext(ctx, "Ignoring an entry below a replaced folder", "path", row.rel)
			}
			delete(plan, row.rel)
			continue
		}
		if err := validateResult(row, true); err != nil {
			return nil, err
		}
	}
	err := baseline(func(e Entry) error {
		row, err := locateEntry(roots, e)
		if err != nil {
			return err
		}
		if err := validateResult(row, false); err != nil {
			return err
		}
		if parent := replacement(row.rel); parent != nil {
			// These manifests contain no directory rows. Each baseline child
			// proves its parents existed, but says nothing about their permissions.
			if parent.base != nil && !os.FileMode(parent.base.Mode).IsDir() {
				return fmt.Errorf("invalid baseline parent %q", parent.rel)
			}
			parent.base = &File{Mode: uint32(os.ModeDir), Opaque: true}
			for p, rel := filepath.Dir(row.rel), path.Dir(e.ScopeRel); p != parent.rel; p, rel = filepath.Dir(p), path.Dir(rel) {
				if plan[p] != nil {
					continue
				}

				dir := Entry{RootID: e.RootID, ScopeRel: rel, Path: projectroot.BaselineDisplayPath(roots, e.RootID, rel), File: File{Deleted: true}}
				plan[p] = &resultEntry{restoreEntry: restoreEntry{Entry: dir, rel: p}, base: parent.base}
			}
			row.File = File{Deleted: true}
			plan[row.rel] = &resultEntry{restoreEntry: row, base: &e.File}
		} else if change := plan[row.rel]; change != nil {
			if change.base != nil {
				return fmt.Errorf("inconsistent baseline entry %q", row.rel)
			}
			change.base = &e.File
		} else if unchanged != nil {
			unchanged(row)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]resultEntry, 0, len(plan))
	for _, change := range plan {
		out = append(out, *change)
	}
	slices.SortFunc(out, func(a, b resultEntry) int { return strings.Compare(a.rel, b.rel) })
	return out, nil
}

func validateResult(row restoreEntry, overlay bool) error {
	f := row.File
	switch os.FileMode(f.Mode).Type() {
	case os.ModeDir:
		if !f.Deleted && f.LinkTarget == "" && f.SHA256 == "" {
			return nil
		}
	case os.ModeSymlink:
		if !f.Deleted && f.LinkTarget != "" && f.SHA256 == "" {
			return nil
		}
	case 0:
		if f.Deleted && overlay || !f.Deleted && f.LinkTarget == "" && (f.SHA256 != "" && !f.Opaque || !overlay && f.Opaque) {
			return nil
		}
	default:
	}
	return fmt.Errorf("inconsistent branch entry %q", row.rel)
}

func rebuildPlan(ctx context.Context, baseline, overlay *Reader, roots []projectroot.RootRef) ([]restoreEntry, int, error) {
	var out []restoreEntry
	changes, err := resultPlan(ctx, baseline, overlay, roots, func(row restoreEntry) { out = append(out, row) })
	if err != nil {
		return nil, 0, err
	}
	var deleted int
	for _, e := range changes {
		if e.File.Deleted {
			deleted++
			continue
		}
		out = append(out, e.restoreEntry)
	}
	slices.SortFunc(out, func(a, b restoreEntry) int { return strings.Compare(a.rel, b.rel) })
	// Check the entire shape before creating even the first file.
	leaves := map[string]bool{}
	for _, row := range out {
		for p := filepath.Dir(row.rel); p != "."; p = filepath.Dir(p) {
			if leaves[p] {
				return nil, 0, fmt.Errorf("branch entry %q below file %q", row.rel, p)
			}
		}
		leaves[row.rel] = !os.FileMode(row.File.Mode).IsDir()
	}
	slices.SortStableFunc(out, func(a, b restoreEntry) int {
		if (a.File.LinkTarget != "") == (b.File.LinkTarget != "") {
			return 0
		}
		if a.File.LinkTarget == "" {
			return -1
		}
		return 1
	})
	return out, deleted, nil
}
