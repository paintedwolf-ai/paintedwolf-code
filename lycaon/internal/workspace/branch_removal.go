package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/enginepaths"
)

// RemovalConsent allows the removal of one branch tree for as long as its hold lasts. Only the check for
// work that nothing else holds gives one, under that hold, so nothing comes between the two.
type RemovalConsent struct{ hold *BranchHold }

// checkedRemoval runs the check for a removal under the branch's hold. It is the only place that consents.
// A caller that gave up before it consents removes nothing, and nobody stops a removal that it allowed.
func checkedRemoval(ctx context.Context, hold *BranchHold, check func(root string) error) (RemovalConsent, error) {
	if hold == nil || hold.released {
		return RemovalConsent{}, errNoRemovalConsent
	}
	if err := check(hold.root); err != nil {
		return RemovalConsent{}, err
	}
	if err := ctx.Err(); err != nil {
		return RemovalConsent{}, err
	}
	return RemovalConsent{hold: hold}, nil
}

// place is the branch that the consent is for.
func (c RemovalConsent) place() (string, error) {
	if c.hold == nil || c.hold.released {
		return "", errNoRemovalConsent
	}
	return c.hold.root, RefuseMountedBranch(c.hold.root)
}

var errNoRemovalConsent = errors.New("no consent to remove a worker branch")

// removeTree deletes the branch tree and leaves its record.
func (c RemovalConsent) removeTree() error {
	root, err := c.place()
	if err != nil {
		return err
	}
	if err := os.RemoveAll(root); err != nil {
		return fmt.Errorf("remove worker branch %s: %w", root, err)
	}
	return nil
}

// removeBranch deletes the branch's record and then its tree. A tree without a record is one whose
// removal began.
func (c RemovalConsent) removeBranch() error {
	root, err := c.place()
	if err != nil {
		return err
	}
	if err := removeBranchRecord(root); err != nil {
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

// removeEvictedStorage deletes the storage of an evicted copy's view, which released it last.
func removeEvictedStorage(dir string) error { return os.RemoveAll(dir) }

// discardUnfinishedCopy deletes a copy that this process began and could not finish.
func discardUnfinishedCopy(destination string) { _ = os.RemoveAll(destination) }
