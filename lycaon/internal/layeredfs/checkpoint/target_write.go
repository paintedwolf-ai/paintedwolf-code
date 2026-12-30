package checkpoint

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fssync"
)

func (tree *promotionTargets) applyPlannedChange(ch PlannedChange) error {
	root, err := tree.openTargetRoot(ch.Path.RootID)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if ch.Action == ActionNoop {
		return nil
	}
	if ch.Action == ActionDelete {
		at, err := root.entry(ch.Path.Rel)
		if err != nil {
			return err
		}
		defer at.close()
		if at.parent == nil {
			return nil
		}
		if err := at.parent.RemoveAll(at.name); err != nil {
			return err
		}
		return syncTargetParent(at.parent)
	}
	at, err := tree.prepareEntry(root, ch.Path)
	if err != nil {
		return err
	}
	defer at.close()
	if ch.Action == ActionReplaceWithDirectory || ch.Action == ActionReplaceDirWithRegular {
		if err := at.parent.RemoveAll(at.name); err != nil {
			return err
		}
	}
	switch ch.Action {
	case ActionMkdir, ActionReplaceWithDirectory:
		return tree.makeTargetDirectory(at.parent, ch.Path, ch.Mode.Perm(), ch.Xattrs)
	case ActionWriteRegular, ActionReplaceDirWithRegular:
		return tree.writeTargetRegular(at.parent, ch)
	case ActionSymlink:
		if err := at.parent.RemoveAll(at.name); err != nil {
			return err
		}
		return at.parent.Symlink(ch.LinkTarget, at.name)
	case ActionHardLink:
		if ch.HardLinkSource == nil || ch.HardLinkSource.RootID != ch.Path.RootID {
			return syscall.EXDEV
		}
		src, err := root.entry(ch.HardLinkSource.Rel)
		if err != nil {
			return err
		}
		defer src.close()
		source, err := src.open()
		if err != nil {
			return err
		}
		defer func() { _ = source.Close() }()
		if tree.recordPostimage != nil {
			if err := tree.recordPostimage(ch.Path, source); err != nil {
				return err
			}
		}
		if err := at.parent.RemoveAll(at.name); err != nil {
			return err
		}
		at.parent.observe.saw("link")
		return fseffect.LinkRegularChild(src.parent.root, src.name, at.parent.root, at.name)
	default:
		return fmt.Errorf("checkpoint: unsupported action %q", ch.Action)
	}
}

func (tree *promotionTargets) writeTargetRegular(root *targetRoot, ch PlannedChange) error {
	data := ch.MergedBytes
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	temp := ".checkpoint-" + hex.EncodeToString(random[:])
	defer fseffect.HoldStagingBeside(root.Name(), filepath.Base(temp))()
	mode := ch.Mode.Perm()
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
	if err := root.Rename(temp, filepath.Base(ch.Path.Rel)); err != nil {
		return err
	}
	published = true
	return syncTargetParent(root)
}
func syncTargetParent(root *targetRoot) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return fssync.File(dir)
}
