package sourcecatalog

import (
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// resolvePhysicalDir resolves rootPath's physical directory outside store and
// delivery locks. When resolution fails it reports ("", false) so an unknown
// place is never cached as known and is retried once the drive answers.
func resolvePhysicalDir(resolve func(string) (string, error), rootPath string) (string, bool) {
	cleaned := cleanAbs(rootPath)
	if cleaned == "" {
		return "", false
	}
	holds.filesystemCall()
	if resolve != nil {
		resolved, err := resolve(cleaned)
		if err != nil {
			return "", false
		}
		return filepath.Clean(resolved), true
	}
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", false
	}
	return filepath.Clean(resolved), true
}

func (c *TreeStores) resolvePhysicalDir(rootPath string) (string, bool) {
	var resolve func(string) (string, error)
	if c != nil {
		resolve = c.resolveRoot
	}
	return resolvePhysicalDir(resolve, rootPath)
}

// treeChangesForKnownPlaces maps eventRoot's changed paths onto indexRoot using
// only cleaned lexical paths and the store's already-known physical directory
// indexPhys (empty when unknown). It never performs filesystem access.
func treeChangesForKnownPlaces(eventRoot, indexRoot, indexPhys string, paths []string) ([]string, bool) {
	evClean, idxClean := cleanAbs(eventRoot), cleanAbs(indexRoot)
	if out, ok := treeChangesBetweenCleaned(evClean, idxClean, paths); ok {
		return out, true
	}
	if indexPhys == "" || indexPhys == idxClean {
		return nil, false
	}
	return treeChangesBetweenCleaned(evClean, indexPhys, paths)
}

// validateObservationDirectoryInMemory checks root scope and private-tree
// exclusions using the store's already-resolved physical key without touching
// the filesystem.
func validateObservationDirectoryInMemory(root Root, rootKey, dir string) error {
	if root.Only != "" && normalizeDir(dir) != "." || root.hidden(dir) {
		return os.ErrPermission
	}
	if filepath.IsAbs(dir) || sandbox.HasParentTraversal(dir) {
		return os.ErrPermission
	}
	if repochange.IsPrivatePathByKey(rootKey, dir) {
		return os.ErrPermission
	}
	return nil
}
