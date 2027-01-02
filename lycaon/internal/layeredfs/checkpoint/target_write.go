package checkpoint

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// applyPlannedChange makes one change where the target was last seen to hold was. What another
// program saved there since then stays, and the change fails.
func (tree *promotionTargets) applyPlannedChange(ch PlannedChange, was targetImage) error {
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
		if err := clearTarget(at.parent, at.name, was); err != nil {
			return err
		}
		return syncTargetParent(at.parent)
	}
	at, err := tree.prepareEntry(root, ch.Path)
	if err != nil {
		return err
	}
	defer at.close()
	if ch.Action == ActionReplaceWithDirectory || ch.Action != ActionMkdir && was.Kind == layeredfs.EntryDirectory {
		if err := clearTarget(at.parent, at.name, was); err != nil {
			return err
		}
		was = targetImage{}
	}
	switch ch.Action {
	case ActionMkdir, ActionReplaceWithDirectory:
		return tree.makeTargetDirectory(at.parent, ch.Path, ch.Mode.Perm(), ch.Xattrs)
	case ActionWriteRegular, ActionReplaceDirWithRegular:
		return tree.writeTargetRegular(at.parent, ch, was)
	case ActionSymlink:
		return publishTargetName(at.parent, at.name, was, func(temp string) error {
			return at.parent.Symlink(ch.LinkTarget, temp)
		})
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
		return publishTargetName(at.parent, at.name, was, func(temp string) error {
			at.parent.observe.saw("link")
			return fseffect.LinkRegularChild(src.parent.root, src.name, at.parent.root, temp)
		})
	default:
		return fmt.Errorf("checkpoint: unsupported action %q", ch.Action)
	}
}

// stagedTargetName names an entry prepared beside its target and hides it from observers until the
// returned function runs.
func stagedTargetName(root *targetRoot) (string, func(), error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", nil, err
	}
	name := ".checkpoint-" + hex.EncodeToString(random[:])
	return name, fseffect.HoldStagingBeside(root.Name(), name), nil
}

// discardStaged removes a prepared entry, unless its name holds another one by now.
func discardStaged(root *targetRoot, name string, prepared os.FileInfo) {
	if current, err := root.Lstat(name); err == nil && os.SameFile(prepared, current) {
		_ = root.Remove(name)
	}
}

// clearTarget removes what a target was last seen to hold. Anything newer stays, and so does the
// folder around it.
func clearTarget(root *targetRoot, name string, was targetImage) error {
	switch was.Kind {
	case layeredfs.EntryRegular, layeredfs.EntrySymlink:
	case layeredfs.EntryDirectory:
		return clearFolder(root, name, was.entries)
	default:
		return nil
	}
	temp, release, err := stagedTargetName(root)
	if err != nil {
		return err
	}
	defer release()
	return root.withdraw(temp, name, was.occupant())
}

func clearFolder(root *targetRoot, name string, entries map[string]targetImage) error {
	if len(entries) > 0 {
		folder, err := root.openFolder(name)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer func() { _ = folder.root.Close() }()
		for _, child := range slices.Sorted(maps.Keys(entries)) {
			if err := clearTarget(folder, child, entries[child]); err != nil {
				return err
			}
		}
	}
	return root.removeEmptyFolder(name)
}

// publishTargetName gives an entry made by create the target's name.
func publishTargetName(root *targetRoot, name string, was targetImage, create func(temp string) error) error {
	temp, release, err := stagedTargetName(root)
	if err != nil {
		return err
	}
	defer release()
	if err := create(temp); err != nil {
		return err
	}
	prepared, err := root.Lstat(temp)
	if err != nil {
		return err
	}
	// Renaming one name of a file over another name of it leaves both.
	defer discardStaged(root, temp, prepared)
	return root.publish(temp, name, was.occupant())
}

func (tree *promotionTargets) writeTargetRegular(root *targetRoot, ch PlannedChange, was targetImage) error {
	temp, release, err := stagedTargetName(root)
	if err != nil {
		return err
	}
	defer release()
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
			discardStaged(root, temp, identity)
		}
	}()
	if _, _, err := tree.copyContent(file, ch); err != nil {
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
	if err := root.publish(temp, filepath.Base(ch.Path.Rel), was.occupant()); err != nil {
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
