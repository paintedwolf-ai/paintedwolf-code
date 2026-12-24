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
)

// ChangedWorkingFile is one changed path of a materialized tree. An empty Source means the
// path no longer exists in the tree.
type ChangedWorkingFile struct {
	Path   layeredfs.QualifiedPath
	Source string
}

// TreeAfter says what becomes of a worker's tree after its work was kept.
type TreeAfter bool

const (
	// TreeRemoved lets the kept copy share its files with the tree, because the tree goes next.
	TreeRemoved TreeAfter = false
	// TreeStays keeps a copy that a later write into the tree cannot change.
	TreeStays TreeAfter = true
)

// PreserveChangedWorkingFiles retains the changed paths of a materialized worker's tree in
// its view's quarantine, under the same record and inventory as interrupted mounted work.
// Nothing else holds a materialized worker's unpromoted bytes once its tree is deleted.
func (c *Coordinator) PreserveChangedWorkingFiles(workerID, viewID, diag string, changed []ChangedWorkingFile, after TreeAfter) (*InterruptedWorkingRecord, error) {
	if len(changed) == 0 {
		return nil, nil
	}
	return preserveInQuarantine(c, InterruptedWorkingRecord{
		WorkerID: workerID, ViewID: viewID, InterruptedPhase: PhaseRelease, Diagnostic: diag,
	}, func() (salvagedWork, error) {
		work := salvagedWork{op: "cancel", paths: make([]layeredfs.QualifiedPath, 0, len(changed)), removedNext: after == TreeRemoved}
		for _, file := range changed {
			rel := filepath.Join(file.Path.RootID, filepath.FromSlash(file.Path.Rel))
			if file.Path.RootID == "" || file.Path.Rel == "" || !filepath.IsLocal(rel) {
				return work, fmt.Errorf("%w: changed path %q in root %q", ErrCorruptRecoveryMetadata, file.Path.Rel, file.Path.RootID)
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
				work.entries = append(work.entries, salvagedEntry{src: file.Source, rel: filepath.Join(changedFilesDirName, rel), info: info})
			}
		}
		return work, nil
	})
}

// PreserveWholeWorkingTree retains a tree whose changes cannot be listed, so nothing
// can say which paths matter. The record says the scope is unknown. Linking costs no file data
// even though every entry is kept.
func (c *Coordinator) PreserveWholeWorkingTree(workerID, viewID, diag, tree string, after TreeAfter) (*InterruptedWorkingRecord, error) {
	return preserveInQuarantine(c, InterruptedWorkingRecord{
		WorkerID: workerID, ViewID: viewID, InterruptedPhase: PhaseRelease, Diagnostic: diag,
	}, func() (salvagedWork, error) {
		entries, err := listTree(tree, wholeTreeDirName)
		return salvagedWork{op: "cancel", unknownScope: true, entries: entries, removedNext: after == TreeRemoved}, err
	})
}
