package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/enginepaths"
)

// RemovalConsent allows the removal of one branch tree. Only the check for work that nothing else holds
// gives one, so no caller can remove a tree without it.
type RemovalConsent struct{ root string }

var errNoRemovalConsent = errors.New("no consent to remove a worker branch")

// removeTree deletes the branch tree and leaves its record.
func (c RemovalConsent) removeTree() error {
	if c.root == "" {
		return errNoRemovalConsent
	}
	if err := RefuseMountedBranch(c.root); err != nil {
		return err
	}
	if err := os.RemoveAll(c.root); err != nil {
		return fmt.Errorf("remove worker branch %s: %w", c.root, err)
	}
	return nil
}

// removeBranch deletes the branch's record and then its tree. A tree without a record is one whose
// removal began.
func (c RemovalConsent) removeBranch() error {
	if c.root == "" {
		return errNoRemovalConsent
	}
	if err := RefuseMountedBranch(c.root); err != nil {
		return err
	}
	if err := removeBranchRecord(c.root); err != nil {
		return err
	}
	return c.removeTree()
}

// removeBranchRecord deletes what the engine recorded about a branch beside its tree.
func removeBranchRecord(root string) error {
	if err := os.RemoveAll(enginepaths.MetaDirForBranchRoot(root)); err != nil {
		return fmt.Errorf("remove the record of worker branch %s: %w", root, err)
	}
	return nil
}

// removeRecordPart deletes one entry of a branch's record.
func removeRecordPart(root, name string) error {
	if name == "" || name == "." || filepath.Base(name) != name {
		return fmt.Errorf("remove from the record of worker branch %s: invalid entry %q", root, name)
	}
	return os.RemoveAll(filepath.Join(enginepaths.MetaDirForBranchRoot(root), name))
}

// discardUnfinishedCopy deletes a copy that this process began and could not finish.
func discardUnfinishedCopy(destination string) { _ = os.RemoveAll(destination) }
