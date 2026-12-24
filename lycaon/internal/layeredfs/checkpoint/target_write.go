package checkpoint

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// applyPlannedChange publishes one change to a target that is still what was noted. What another
// program saved there since then stays.
func (tree *promotionTargets) applyPlannedChange(ch PlannedChange, noted fseffect.Noted) error {
	root, err := tree.openTargetRoot(ch.Path.RootID)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return withWritableParent(root, ch.Path.Rel, func() error {
		err := tree.applyPlannedChangeInRoot(root, ch, noted)
		if errors.Is(err, os.ErrExist) || errors.Is(err, fseffect.ErrPredicateChanged) {
			return fmt.Errorf("%w: path %s changed during promotion: %w", ErrStalePreviewTargetChanged, pathKey(ch.Path), err)
		}
		return err
	})
}

func (tree *promotionTargets) applyPlannedChangeInRoot(root *targetRoot, ch PlannedChange, noted fseffect.Noted) error {
	switch ch.Action {
	case ActionNoop:
		return nil
	case ActionDelete:
		if err := root.RemoveNoted(ch.Path.Rel, noted, tree.exchange(ch.Path)); err != nil && !errors.Is(err, syscall.ENOTDIR) {
			return err
		}
		return syncTargetParent(root, ch.Path.Rel)
	case ActionWriteRegular, ActionMkdir, ActionSymlink, ActionHardLink:
		// These actions retain the current namespace until publication below.
	case ActionReplaceWithDirectory, ActionReplaceDirWithRegular:
		if err := root.RemoveNoted(ch.Path.Rel, noted, tree.exchange(ch.Path)); err != nil {
			return err
		}
		noted = fseffect.Noted{}
	}
	switch ch.Action {
	case ActionMkdir, ActionReplaceWithDirectory:
		return tree.makeTargetDirectory(root, ch.Path, pickMode(ch.Mode, 0755).Perm(), ch.Xattrs)
	case ActionWriteRegular, ActionReplaceDirWithRegular:
		return tree.writeTargetRegular(root, ch, noted)
	case ActionSymlink, ActionHardLink:
		if err := tree.ensureTargetParents(root, ch.Path); err != nil {
			return err
		}
		if ch.Action == ActionHardLink && (ch.HardLinkSource == nil || ch.HardLinkSource.RootID != ch.Path.RootID) {
			return syscall.EXDEV
		}
		if ch.Action == ActionHardLink {
			source, err := root.Open(ch.HardLinkSource.Rel)
			if err != nil {
				return err
			}
			if tree.recordPostimage != nil {
				err = tree.recordPostimage(ch.Path, source)
			}
			_ = source.Close()
			if err != nil {
				return err
			}
		}
		return tree.linkTarget(root, ch, noted)
	default:
		return fmt.Errorf("checkpoint: unsupported action %q", ch.Action)
	}
}

func (tree *promotionTargets) writeTargetRegular(root *targetRoot, ch PlannedChange, noted fseffect.Noted) error {
	data := ch.MergedBytes
	if data == nil && ch.MergedSHA256 != "" {
		var err error
		data, err = tree.store.ReadBlob(ch.MergedSHA256)
		if err != nil {
			return err
		}
	}
	parent := filepath.Dir(ch.Path.Rel)
	if err := tree.ensureTargetParents(root, ch.Path); err != nil {
		return err
	}
	temp, release, err := stagedBeside(root, ch.Path.Rel)
	if err != nil {
		return err
	}
	defer release()
	mode := pickMode(ch.Mode, 0644).Perm()
	file, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	identity, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	published := false
	defer func() {
		_ = file.Close()
		if !published {
			if current, err := root.Lstat(temp); err == nil && os.SameFile(identity, current) {
				_ = root.Remove(temp)
			}
		}
	}()
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := applyFileXattrs(file, ch.Xattrs); err != nil {
		return err
	}
	if err := file.Chmod(mode); err != nil {
		return err
	}
	if tree.recordPostimage != nil {
		if err := tree.recordPostimage(ch.Path, file); err != nil {
			return err
		}
	}
	if err := fssync.File(file); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	current, err := root.Lstat(temp)
	if err != nil {
		return err
	}
	if !os.SameFile(identity, current) {
		return ErrStalePreviewTargetChanged
	}
	if err := root.ReplaceNoted(temp, ch.Path.Rel, noted, tree.exchange(ch.Path)); err != nil {
		return err
	}
	published = true
	dir, err := root.Open(parent)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return fssync.File(dir)
}

// syncTargetParent makes a removal durable when its parent still exists.
func syncTargetParent(root *targetRoot, rel string) error {
	dir, err := root.Open(filepath.Dir(rel))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if info, sErr := dir.Stat(); sErr == nil && !info.IsDir() {
		return nil
	}
	return fssync.File(dir)
}

// stagedBeside reserves a name next to rel. The returned function ends its hold
// once the entry is gone.
func stagedBeside(root *targetRoot, rel string) (string, func(), error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", nil, err
	}
	name := ".checkpoint-" + hex.EncodeToString(random[:])
	parent := filepath.Dir(rel)
	return filepath.Join(parent, name), fseffect.HoldStagingBeside(filepath.Join(root.Name(), parent), name), nil
}

// exchange names the promotion's change of one target for fseffect.SettleExchange.
func (tree *promotionTargets) exchange(path layeredfs.QualifiedPath) string {
	return tree.id + "\x00" + pathKey(path)
}

// linkTarget puts a symbolic or hard link at the target.
func (tree *promotionTargets) linkTarget(root *targetRoot, ch PlannedChange, noted fseffect.Noted) error {
	if noted.Directory() {
		if err := root.RemoveNoted(ch.Path.Rel, noted, tree.exchange(ch.Path)); err != nil {
			return err
		}
		noted = fseffect.Noted{}
	}
	name := ch.Path.Rel
	var err error
	if noted.Present() {
		var release func()
		if name, release, err = stagedBeside(root, name); err != nil {
			return err
		}
		defer release()
	}
	if ch.Action == ActionSymlink {
		err = root.Symlink(ch.LinkTarget, name)
	} else {
		err = root.Link(ch.HardLinkSource.Rel, name)
	}
	if err != nil || !noted.Present() {
		return err
	}
	return root.ReplaceNoted(name, ch.Path.Rel, noted, tree.exchange(ch.Path))
}
