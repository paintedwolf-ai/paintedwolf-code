package search

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/sourcecatalog"
)

type codeIndexSelection struct {
	include bool
	paths   []string
}

// Literal positive paths request only the named lazy subtree, alongside ordinary source.
func codeIndexSelections(ctx context.Context, catalog *sourcecatalog.Catalog, root CodeRoot, query Node, flags MatchFlags, include bool) []codeIndexSelection {
	if include {
		return []codeIndexSelection{{include: true}}
	}
	targets := append(positivePathTargets(query, false), flags.Include...)
	var selected []string
	for _, target := range targets {
		target = strings.TrimSpace(target)
		if strings.ContainsAny(target, "*?[") || filepath.IsAbs(target) {
			continue
		}
		clean := filepath.ToSlash(filepath.Clean(target))
		if clean != target || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
			continue
		}
		info, err := os.Stat(filepath.Join(root.Path, filepath.FromSlash(clean)))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		// The listing of a target that cannot be inspected reports the gap.
		if catalog.BoundaryPath(ctx, root.Path, clean, err == nil && info.IsDir()) == "" {
			continue
		}
		selected = append(selected, clean)
	}
	slices.Sort(selected)
	selected = slices.Compact(selected)
	kept := selected[:0]
	for _, selectedPath := range selected {
		if len(kept) > 0 && strings.HasPrefix(selectedPath, kept[len(kept)-1]+"/") {
			continue
		}
		kept = append(kept, selectedPath)
	}
	result := []codeIndexSelection{{}}
	if len(kept) > 0 {
		result = append(result, codeIndexSelection{paths: kept})
	}
	return result
}

// TargetsBoundaryPaths reports whether the symbol leg requests dependency or
// boundary subtrees (via IncludeDependencies or literal path targets) that the
// first-party declaration inventory excludes.
func (l *SymbolPlanLeg) TargetsBoundaryPaths(ctx context.Context, catalog *sourcecatalog.Catalog, rootPath string) bool {
	if l == nil {
		return false
	}
	if l.IncludeDependencies {
		return true
	}
	for _, sel := range codeIndexSelections(ctx, catalog, CodeRoot{Path: rootPath}, l.Query, l.Flags, false) {
		if sel.include || len(sel.paths) > 0 {
			return true
		}
	}
	return false
}
