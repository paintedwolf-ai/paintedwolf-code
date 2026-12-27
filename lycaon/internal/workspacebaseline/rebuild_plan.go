package workspacebaseline

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
)

type restoreEntry struct {
	Entry
	overlay bool
	rel     string
}

func rebuildPlan(ctx context.Context, baseline, overlay *Reader, roots []projectroot.RootRef) ([]restoreEntry, int, error) {
	entries := make(map[string]restoreEntry)
	for _, r := range []*Reader{baseline, overlay} {
		if r == nil {
			continue
		}
		err := r.EachIdentity(ctx, roots, func(e Entry) error {
			base, rel, err := branchLocationAt(roots, ".", e.RootID, e.ScopeRel)
			if err != nil {
				return err
			}
			name := filepath.Join(base, rel)
			if !filepath.IsLocal(name) || name == "." {
				return fmt.Errorf("invalid branch entry %q", name)
			}
			if previous, exists := entries[name]; exists && previous.overlay == (r == overlay) {
				return fmt.Errorf("duplicate branch entry %q", name)
			}
			entries[name] = restoreEntry{Entry: e, overlay: r == overlay, rel: name}
			return nil
		})
		if err != nil {
			return nil, 0, err
		}
	}
	return finalEntries(ctx, entries)
}

// Older results can include rows from behind a replacement link. The
// replacement itself is authoritative even for unchanged baseline rows.
func finalEntries(ctx context.Context, entries map[string]restoreEntry) ([]restoreEntry, int, error) {
	var deleted int
	var out []restoreEntry
	for _, entry := range entries {
		if entry.File.Deleted {
			deleted++
			continue
		}
		hidden := false
		for parent := filepath.Dir(entry.rel); parent != "."; parent = filepath.Dir(parent) {
			ancestor, ok := entries[parent]
			if !ok || ancestor.File.Deleted || os.FileMode(ancestor.File.Mode).IsDir() {
				continue
			}
			if ancestor.overlay {
				hidden = true
				break
			}
		}
		if hidden {
			slog.WarnContext(ctx, "Ignoring an entry below a replaced folder", "path", entry.rel)
			continue
		}
		for parent := filepath.Dir(entry.rel); parent != "."; parent = filepath.Dir(parent) {
			if ancestor, ok := entries[parent]; ok && !ancestor.File.Deleted && !os.FileMode(ancestor.File.Mode).IsDir() {
				return nil, 0, fmt.Errorf("branch entry %q below file %q", entry.rel, parent)
			}
		}
		mode := os.FileMode(entry.File.Mode)
		f := entry.File
		switch {
		case mode.IsDir() && f.LinkTarget == "" && f.SHA256 == "":
		case mode.IsRegular() && f.LinkTarget == "" && (f.SHA256 != "" || !entry.overlay && f.Opaque):
		case mode&os.ModeSymlink != 0 && f.LinkTarget != "" && f.SHA256 == "":
		default:
			return nil, 0, fmt.Errorf("inconsistent branch entry %q", entry.rel)
		}
		out = append(out, entry)
	}
	slices.SortFunc(out, func(a, b restoreEntry) int {
		if (a.File.LinkTarget != "") != (b.File.LinkTarget != "") {
			if a.File.LinkTarget == "" {
				return -1
			}
			return 1
		}
		return strings.Compare(a.rel, b.rel)
	})
	return out, deleted, nil
}
