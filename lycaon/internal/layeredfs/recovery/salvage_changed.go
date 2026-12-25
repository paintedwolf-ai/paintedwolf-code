package recovery

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

const (
	// changedFilesDirName holds a materialized worker's changed paths inside its quarantine, by
	// root id and root-relative path. A path recorded as affected with nothing here was deleted.
	changedFilesDirName = "changed"
	// wholeTreeDirName holds a whole tree whose changes could not be listed.
	wholeTreeDirName = "tree"
	// treeRemovalOp says in a record that its work comes from a tree about to be removed.
	treeRemovalOp = "remove_workspace"
)

// ChangedWorkingFile is one changed path of a materialized tree. An empty Source means the
// path no longer exists in the tree.
type ChangedWorkingFile struct {
	Path   layeredfs.QualifiedPath
	Source string
}

// PreserveChangedWorkingFiles retains the changed paths of a materialized worker's tree in
// its view's quarantine, under the same record and inventory as interrupted mounted work.
// Nothing else holds a materialized worker's unpromoted bytes once its tree is deleted.
func (c *Coordinator) PreserveChangedWorkingFiles(workerID, viewID, diag string, changed []ChangedWorkingFile) (*InterruptedWorkingRecord, error) {
	if len(changed) == 0 {
		return nil, nil
	}
	return preserveInQuarantine(c, InterruptedWorkingRecord{
		WorkerID: workerID, ViewID: viewID, InterruptedPhase: PhaseRelease, Diagnostic: diag,
	}, func() (salvagedWork, error) {
		work := salvagedWork{op: treeRemovalOp, paths: make([]layeredfs.QualifiedPath, 0, len(changed)), removedNext: true}
		for _, file := range changed {
			rel, err := changedFilePlace(file.Path)
			if err != nil {
				return work, err
			}
			work.paths = append(work.paths, file.Path)
			if file.Source == "" {
				continue
			}
			info, err := os.Lstat(file.Source)
			if err != nil {
				return work, err
			}
			if !info.IsDir() {
				work.entries = append(work.entries, salvagedEntry{src: file.Source, rel: rel, info: info})
			}
		}
		return work, nil
	})
}

// changedFilePlace is where a quarantine keeps a changed file.
func changedFilePlace(path layeredfs.QualifiedPath) (string, error) {
	rel := filepath.Join(path.RootID, filepath.FromSlash(path.Rel))
	if path.RootID == "" || path.Rel == "" || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%w: changed path %q in root %q", ErrCorruptRecoveryMetadata, path.Rel, path.RootID)
	}
	return filepath.Join(changedFilesDirName, rel), nil
}

// PreserveWholeWorkingTree retains a tree whose changes cannot be listed, so nothing
// can say which paths matter. The record says the scope is unknown. Linking costs no file data
// even though every entry is kept.
func (c *Coordinator) PreserveWholeWorkingTree(workerID, viewID, diag, tree string) (*InterruptedWorkingRecord, error) {
	return preserveInQuarantine(c, InterruptedWorkingRecord{
		WorkerID: workerID, ViewID: viewID, InterruptedPhase: PhaseRelease, Diagnostic: diag,
	}, func() (salvagedWork, error) {
		entries, err := listTree(tree, wholeTreeDirName)
		return salvagedWork{op: treeRemovalOp, unknownScope: true, entries: entries, removedNext: true}, err
	})
}
