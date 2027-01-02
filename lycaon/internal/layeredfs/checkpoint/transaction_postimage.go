package checkpoint

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// Folders stay traversable until their last child has landed. New files must
// still admit reads for verification and writes for attributes.
func (image targetImage) workingMode() os.FileMode {
	switch image.Kind {
	case layeredfs.EntryDirectory:
		return image.Mode | 0700
	case layeredfs.EntryRegular:
		return image.Mode | 0600
	case layeredfs.EntryAbsent, layeredfs.EntrySymlink, layeredfs.EntryFIFO, layeredfs.EntrySocket:
		return image.Mode
	}
	return image.Mode
}

func (target *targetUndo) recordOpenModes() {
	if target.Before.Kind == layeredfs.EntryDirectory && target.Before.workingMode() != target.Before.Mode && target.Before.managed {
		target.BeforeID = target.Before.identity
		target.allowWorkingMode(target.Before)
	}
	target.allowWorkingMode(target.After)
}

func (target *targetUndo) allowWorkingMode(image targetImage) {
	if image.Mode == image.workingMode() {
		return
	}
	image.Mode = image.workingMode()
	target.Prior = append(target.Prior, image)
}

func (txn *Transaction) recordPostimage(path layeredfs.QualifiedPath, file *os.File) error {
	idx, ok := txn.index[path]
	if !ok {
		return fmt.Errorf("checkpoint: unrecorded promotion target %s", pathKey(path))
	}
	target := &txn.journal.Targets[idx]
	attrs, err := layeredfs.FileXattrs(file)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Mode().Perm() != target.After.workingMode() || !sameAttributes(attrs, target.After.Xattrs) {
		return ErrStalePreviewTargetChanged
	}
	if target.After.workingMode() != target.After.Mode {
		target.AfterID, err = fspath.FileIdentity(file)
	}
	return err
}

// The journal is ordered by path, so a parent precedes its children.
func (txn *Transaction) openOriginalFolders() error {
	for i := range txn.journal.Targets {
		t := &txn.journal.Targets[i]
		if t.BeforeID == "" {
			continue
		}
		if err := txn.changeMode(t.Path, t.Before, t.BeforeID, t.Before.workingMode()); err != nil {
			return err
		}
		if !t.replacesFolder() && t.After.Mode != t.After.workingMode() {
			t.AfterID = t.BeforeID
		}
	}
	return nil
}

func (txn *Transaction) finishPermissions() error {
	targets := txn.journal.Targets
	if !slices.ContainsFunc(targets, func(t targetUndo) bool { return t.AfterID != "" }) {
		return nil
	}
	// Persist every inode before closing the first one.
	if err := txn.saveJournal(txn.journal); err != nil {
		return err
	}
	closed := map[string]bool{}
	for _, t := range slices.Backward(targets) {
		if t.AfterID == "" || closed[t.AfterID] {
			continue
		}
		closed[t.AfterID] = true
		image := t.After
		image.Mode = image.workingMode()
		if err := txn.changeMode(t.Path, image, t.AfterID, t.After.Mode); err != nil {
			return err
		}
	}
	return nil
}

func (txn *Transaction) changeMode(path layeredfs.QualifiedPath, image targetImage, identity string, mode os.FileMode) error {
	root, err := txn.targets.openTargetRoot(path.RootID)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	file, err := root.openEntry(path.Rel)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	id, err := fspath.FileIdentity(file)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !fspath.SameEntryAcrossRestart(identity, id) || info.IsDir() != (image.Kind == layeredfs.EntryDirectory) {
		return ErrStalePreviewTargetChanged
	}
	if info.Mode().Perm() == mode {
		return nil
	}
	if info.Mode().Perm() != image.Mode {
		return ErrStalePreviewTargetChanged
	}
	if err := file.Chmod(mode); err != nil {
		return err
	}
	if err := fssync.File(file); err != nil {
		return err
	}
	return txn.reach(StepPermissionsChanged, pathKey(path))
}

// A restart can find a mixture of final and working permissions. The saved
// identities and both modes are durable before either transition.
func (txn *Transaction) openForRollback() (err error) {
	var opened []targetUndo
	seen := map[string]bool{}
	defer func() {
		if err == nil {
			return
		}
		for _, target := range slices.Backward(opened) {
			closed := target.After
			closed.Mode = closed.workingMode()
			err = errors.Join(err, txn.changeMode(target.Path, closed, target.AfterID, target.After.Mode))
		}
	}()
	for _, target := range txn.journal.Targets {
		if target.AfterID == "" && target.BeforeID == "" {
			continue
		}
		root, openErr := txn.targets.openTargetRoot(target.Path.RootID)
		if openErr != nil {
			return openErr
		}
		was, openErr := openRecordedTarget(root, target)
		_ = root.Close()
		if openErr != nil {
			return fmt.Errorf("checkpoint: cannot inspect %s: %w", pathKey(target.Path), openErr)
		}
		if was != nil && !seen[was.AfterID] {
			seen[was.AfterID] = true
			opened = append(opened, *was)
			if err := txn.reach(StepPermissionsChanged, pathKey(target.Path)); err != nil {
				return err
			}
		}
	}
	return txn.validateTargets(txn.journal)
}
