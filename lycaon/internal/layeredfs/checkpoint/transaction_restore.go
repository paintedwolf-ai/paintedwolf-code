package checkpoint

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

func (txn *Transaction) retainTargetInode(
	path layeredfs.QualifiedPath,
	image targetImage,
	idx int,
	after map[layeredfs.QualifiedPath]targetImage,
) (string, error) {
	rootDir := txn.targets.roots[path.RootID]
	if rootDir == "" {
		return "", layeredfs.ErrInvalidRoot
	}
	slot := targetSlot(idx)
	err := txn.cfg.RetainLink(fseffect.HardLinkRequest{
		Source:   fseffect.Location{Root: rootDir, Rel: path.Rel},
		Location: fseffect.Location{Root: txn.dir, Rel: filepath.Join("retained", slot)},
		DirMode:  0o700,
		Replace:  true,
	})
	if fseffect.HardLinkUnavailable(err) {
		// A lone name is restorable from its before-image blob; aliases need the inode.
		if image.links <= 1 || txn.hasSurvivingInRootPeer(path.RootID, image.identity, after) {
			return "", nil
		}
		return "", fmt.Errorf("checkpoint: cannot retain hard-linked target inode for %s: %w", pathKey(path), err)
	}
	if err != nil {
		return "", err
	}
	retained, rErr := txn.captureRetainedTarget(slot)
	if rErr != nil {
		_ = os.Remove(filepath.Join(txn.retainedDir(), slot))
		return "", rErr
	}
	if retained.identity != image.identity || !sameTarget(retained, image) {
		_ = os.Remove(filepath.Join(txn.retainedDir(), slot))
		return "", ErrStalePreviewTargetChanged
	}
	return slot, nil
}

func (txn *Transaction) hasSurvivingInRootPeer(rootID, identity string, after map[layeredfs.QualifiedPath]targetImage) bool {
	if identity == "" {
		return false
	}
	root, err := txn.targets.openTargetRoot(rootID)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	found := false
	_ = fs.WalkDir(root.FS(), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || rel == "." || entry.IsDir() || !entry.Type().IsRegular() {
			return nil //nolint:nilerr // An entry that cannot be read is not a peer.
		}
		qp := layeredfs.QualifiedPath{RootID: rootID, Rel: filepath.Clean(rel)}
		if _, modified := after[qp]; modified {
			return nil
		}
		file, openErr := root.openEntry(rel)
		if openErr != nil {
			return nil //nolint:nilerr // An entry that cannot be read is not a peer.
		}
		info, statErr := file.Stat()
		id, _, idErr := targetFileIdentityAndLinks(file, info)
		_ = file.Close()
		if statErr == nil && idErr == nil && id == identity {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// recordedGroupMatches compares a journaled inode with a live one, which a restart
// may have moved to a different device number.
func recordedGroupMatches(group, live string) bool {
	return group == "" || fspath.SameEntryAcrossRestart(group, live)
}

func (txn *Transaction) validateRetainedSlot(path layeredfs.QualifiedPath, before targetImage) error {
	if before.Kind != layeredfs.EntryRegular || before.RetainedSlot == "" {
		return nil
	}
	retained, err := txn.captureRetainedTarget(before.RetainedSlot)
	if err != nil {
		return fmt.Errorf("checkpoint: missing retained inode slot %s for %s: %w", before.RetainedSlot, pathKey(path), err)
	}
	if !sameTarget(retained, before) || !recordedGroupMatches(before.HardLinkGroup, retained.identity) {
		return fmt.Errorf("checkpoint: cannot recover diverged retained inode for %s", pathKey(path))
	}
	return nil
}

func (txn *Transaction) captureRetainedTarget(slot string) (targetImage, error) {
	if !safeComponent(slot) {
		return targetImage{}, ErrInvalidManifest
	}
	p := filepath.Join(txn.retainedDir(), slot)
	file, err := os.Open(p)
	if err != nil {
		return targetImage{}, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return targetImage{}, err
	}
	if !info.Mode().IsRegular() {
		return targetImage{}, ErrInvalidManifest
	}
	id, links, err := targetFileIdentityAndLinks(file, info)
	if err != nil {
		return targetImage{}, err
	}
	attrs, err := layeredfs.FileXattrs(file)
	if err != nil {
		return targetImage{}, err
	}
	sha, _, err := hashCopy(io.Discard, file)
	if err != nil {
		return targetImage{}, err
	}
	return targetImage{
		Kind:     layeredfs.EntryRegular,
		Mode:     info.Mode().Perm(),
		SHA256:   sha,
		Size:     info.Size(),
		Xattrs:   attrs,
		identity: id,
		links:    links,
	}, nil
}

func (txn *Transaction) targetMatchesBeforeInode(target targetUndo, current targetImage) bool {
	before := target.Before
	if before.Kind != layeredfs.EntryRegular {
		return true
	}
	if before.RetainedSlot != "" {
		retained, err := txn.captureRetainedTarget(before.RetainedSlot)
		if err != nil {
			return false
		}
		return current.identity != "" && current.identity == retained.identity && recordedGroupMatches(before.HardLinkGroup, retained.identity)
	}
	if before.HardLinkSource != nil {
		if srcImg, err := txn.captureTarget(*before.HardLinkSource); err == nil {
			return current.identity != "" && current.identity == srcImg.identity
		}
		return false
	}
	if before.HardLinkGroup != "" {
		return recordedGroupMatches(before.HardLinkGroup, current.identity)
	}
	return true
}

func (txn *Transaction) restoreRegularTarget(target targetUndo) error {
	before := target.Before
	current, err := txn.captureTarget(target.Path)
	if err != nil {
		return err
	}
	if sameTarget(current, before) && txn.targetMatchesBeforeInode(target, current) {
		return nil
	}
	if err := target.refuseForeign(current); err != nil {
		return err
	}
	root, err := txn.targets.openTargetRoot(target.Path.RootID)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	if err := txn.targets.ensureTargetParents(root, target.Path); err != nil {
		return err
	}
	if before.RetainedSlot != "" {
		retained, rErr := txn.captureRetainedTarget(before.RetainedSlot)
		if rErr != nil {
			return fmt.Errorf("checkpoint: missing retained inode slot %s for %s: %w", before.RetainedSlot, pathKey(target.Path), rErr)
		}
		if !sameTarget(retained, before) || !recordedGroupMatches(before.HardLinkGroup, retained.identity) {
			return fmt.Errorf("checkpoint: retained inode diverged for %s", pathKey(target.Path))
		}
		if err := txn.linkRetained(root, before.RetainedSlot, target.Path.Rel, current); err != nil {
			return err
		}
		return restoreTargetFileMetadata(root, target.Path.Rel, before.Mode, before.Xattrs)
	}
	if before.HardLinkGroup != "" {
		if peerRel, pErr := txn.findHardLinkPeer(root, target.Path.Rel, before); pErr != nil {
			return pErr
		} else if peerRel != "" {
			if err := linkPeer(root, peerRel, target.Path.Rel, current); err != nil {
				return err
			}
			return restoreTargetFileMetadata(root, target.Path.Rel, before.Mode, before.Xattrs)
		}
	}
	if !safeComponent(before.SHA256) {
		return ErrInvalidManifest
	}
	if err := txn.targets.applyPlannedChange(txn.originalContent(target.Path, before), current); err != nil {
		return err
	}
	return restoreTargetFileMetadata(root, target.Path.Rel, before.Mode, before.Xattrs)
}

func (txn *Transaction) restoreHardLinks(targets []targetUndo) error {
	for _, target := range targets {
		source := target.Before.HardLinkSource
		if source == nil {
			continue
		}
		current, err := txn.captureTarget(target.Path)
		if err != nil {
			return err
		}
		if err := target.refuseForeign(current); err != nil {
			return err
		}
		if sameTarget(current, target.Before) && txn.targetMatchesBeforeInode(target, current) {
			continue
		}
		root, err := txn.targets.openTargetRoot(target.Path.RootID)
		if err != nil {
			return err
		}
		err = func() error {
			if err := txn.targets.ensureTargetParents(root, target.Path); err != nil {
				return err
			}
			link := func() error { return linkPeer(root, source.Rel, target.Path.Rel, current) }
			if target.Before.RetainedSlot != "" {
				retained, rErr := txn.captureRetainedTarget(target.Before.RetainedSlot)
				if rErr != nil {
					return fmt.Errorf("checkpoint: missing retained inode slot %s for %s: %w", target.Before.RetainedSlot, pathKey(target.Path), rErr)
				}
				if !sameTarget(retained, target.Before) || !recordedGroupMatches(target.Before.HardLinkGroup, retained.identity) {
					return fmt.Errorf("checkpoint: retained inode diverged for %s", pathKey(target.Path))
				}
				link = func() error {
					return txn.linkRetained(root, target.Before.RetainedSlot, target.Path.Rel, current)
				}
			}
			if err := link(); err != nil {
				return err
			}
			return restoreTargetFileMetadata(root, target.Path.Rel, target.Before.Mode, target.Before.Xattrs)
		}()
		_ = root.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// refuseForeign refuses an entry that is neither free nor in a state this promotion recorded.
func (target targetUndo) refuseForeign(current targetImage) error {
	if current.Kind == layeredfs.EntryAbsent || target.holds(current) {
		return nil
	}
	return fmt.Errorf("%w: %s changed during recovery", ErrStalePreviewTargetChanged, pathKey(target.Path))
}

func (txn *Transaction) linkRetained(root *targetRoot, slot, rel string, was targetImage) error {
	retained, err := os.OpenRoot(txn.retainedDir())
	if err != nil {
		return err
	}
	defer func() { _ = retained.Close() }()
	return linkBack(root, retained, slot, rel, was)
}

func linkPeer(root *targetRoot, peer, rel string, was targetImage) error {
	source, err := root.entry(peer)
	if err != nil {
		return err
	}
	defer source.close()
	if source.parent == nil {
		return os.ErrNotExist
	}
	return linkBack(root, source.parent.root, source.name, rel, was)
}

// linkBack gives an original file the name rel again, where was lay last.
func linkBack(root *targetRoot, from *os.Root, name, rel string, was targetImage) error {
	at, err := root.entry(rel)
	if err != nil {
		return err
	}
	defer at.close()
	if at.parent == nil {
		return ErrStalePreviewTargetChanged
	}
	if err := publishTargetName(at.parent, at.name, was, func(temp string) error {
		at.parent.observe.saw("link")
		return fseffect.LinkRegularChild(from, name, at.parent.root, temp)
	}); err != nil {
		return err
	}
	return syncTargetParent(at.parent)
}

func (txn *Transaction) findHardLinkPeer(root *targetRoot, skipRel string, want targetImage) (string, error) {
	var peer string
	err := fs.WalkDir(root.FS(), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || rel == "." || rel == skipRel || entry.IsDir() || !entry.Type().IsRegular() {
			return nil //nolint:nilerr // An entry that cannot be read is not a peer.
		}
		file, openErr := root.openEntry(rel)
		if openErr != nil {
			return nil //nolint:nilerr // An entry that cannot be read is not a peer.
		}
		info, statErr := file.Stat()
		id, _, idErr := targetFileIdentityAndLinks(file, info)
		_ = file.Close()
		if statErr == nil && idErr == nil && recordedGroupMatches(want.HardLinkGroup, id) {
			peer = filepath.Clean(rel)
			return fs.SkipAll
		}
		return nil
	})
	return peer, err
}

// originalContent writes back what a target held before the landing.
func (txn *Transaction) originalContent(path layeredfs.QualifiedPath, before targetImage) PlannedChange {
	return PlannedChange{
		Path:         path,
		Action:       ActionWriteRegular,
		Mode:         before.Mode,
		MergedSHA256: before.SHA256,
		Source:       FileContent(txn.originalsDir(), before.SHA256),
		Xattrs:       before.Xattrs,
	}
}

func (txn *Transaction) removeTargetEntry(path layeredfs.QualifiedPath, was targetImage) error {
	root, err := txn.targets.openTargetRoot(path.RootID)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	at, err := root.entry(path.Rel)
	if err != nil {
		return err
	}
	defer at.close()
	if at.parent == nil {
		return nil
	}
	return clearTarget(at.parent, at.name, was)
}

func (txn *Transaction) finalizeRestoredDirectories(shallowToDeep []targetUndo) error {
	for i := len(shallowToDeep) - 1; i >= 0; i-- {
		target := shallowToDeep[i]
		if target.Before.Kind != layeredfs.EntryDirectory {
			continue
		}
		root, err := txn.targets.openTargetRoot(target.Path.RootID)
		if err != nil {
			return err
		}
		err = restoreTargetFileMetadata(root, target.Path.Rel, target.Before.Mode, target.Before.Xattrs)
		_ = root.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func restoreTargetFileMetadata(root *targetRoot, rel string, mode os.FileMode, xattrs map[string][]byte) error {
	file, err := root.openEntry(rel)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if err := applyFileXattrs(file, xattrs); err != nil {
		return err
	}
	if info.Mode().Perm() != mode.Perm() {
		if err := file.Chmod(mode.Perm()); err != nil {
			return err
		}
	}
	return fssync.File(file)
}
