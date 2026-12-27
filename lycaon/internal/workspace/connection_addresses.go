package workspace

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/workerplacement"
)

// Resolve only the host directories above our mounts. Looking up a
// recorded target can block on the server we need to settle.
type folderAnchor struct {
	path     string
	resolved string
}

func folderAnchors(stateRoot string) ([]folderAnchor, error) {
	registry, err := workerplacement.Load(stateRoot)
	if err != nil {
		return nil, err
	}
	paths := map[string]bool{stateRoot: true}
	for _, folder := range registry.Folders {
		paths[folder.Path] = paths[folder.Path] || workerplacement.Reachable(folder)
	}
	var roots []folderAnchor
	for path, available := range paths {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		if !available {
			roots = append(roots, folderAnchor{path: abs, resolved: abs})
			continue
		}
		resolved, err := filepath.EvalSymlinks(abs)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		roots = append(roots, folderAnchor{path: abs, resolved: resolved})
	}
	return roots, nil
}

func (idx *connectionInventory) existed(root string) bool {
	// A caller before startup has no inventory of previous workers.
	return root == "" || idx.prior == nil || idx.prior[BranchName(root)]
}

func (idx *connectionInventory) address(path string) (string, bool) {
	if !filepath.IsAbs(path) {
		return "", false
	}
	for _, anchor := range idx.roots {
		if rel, ok := relativeAddress(anchor.path, path); ok {
			return filepath.Join(anchor.resolved, rel), true
		}
		if _, ok := relativeAddress(anchor.resolved, path); ok {
			return filepath.Clean(path), true
		}
	}
	return "", false
}

func (idx *connectionInventory) touches(root, target string) bool {
	a, known := idx.address(root)
	b, located := idx.address(target)
	if !known || !located {
		return idx.existed(root)
	}
	_, below := relativeAddress(a, b)
	_, above := relativeAddress(b, a)
	return below || above
}

func relativeAddress(root, target string) (string, bool) {
	rel, err := filepath.Rel(root, target)
	return rel, err == nil && (rel == "." || filepath.IsLocal(rel))
}
