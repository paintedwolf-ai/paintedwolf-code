package checkpoint

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

func (txn *Transaction) captureTarget(path layeredfs.QualifiedPath) (targetImage, error) {
	root, err := txn.targets.openTargetRoot(path.RootID)
	if err != nil {
		return targetImage{}, err
	}
	defer func() { _ = root.Close() }()
	// Canonical targets have already resolved all project links. An old
	// or new link above this name hides the entry on this side of the change.
	entry, err := root.entry(path.Rel)
	if err != nil {
		return targetImage{}, err
	}
	defer entry.close()
	if entry.parent == nil {
		return targetImage{Kind: layeredfs.EntryAbsent}, nil
	}
	if other, err := txn.inOtherSpelling(root, path); err != nil || other {
		return targetImage{Kind: layeredfs.EntryAbsent}, err
	}
	leaf, at := entry.name, entry.parent
	info, err := at.Lstat(leaf)
	if err != nil {
		if isAbsent(err) {
			return targetImage{Kind: layeredfs.EntryAbsent}, nil
		}
		return targetImage{}, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		link, err := at.Readlink(leaf)
		if err != nil {
			return targetImage{}, err
		}
		return targetImage{Kind: layeredfs.EntrySymlink, LinkTarget: link}, nil
	}
	if !info.Mode().IsRegular() && !info.Mode().IsDir() {
		return targetImage{}, fmt.Errorf("checkpoint: unsupported target entry type %s", info.Mode())
	}
	file, err := entry.open()
	if err != nil {
		return targetImage{}, err
	}
	defer func() { _ = file.Close() }()
	held, err := file.Stat()
	if err != nil {
		return targetImage{}, err
	}
	if !os.SameFile(info, held) || held.Mode().Type() != info.Mode().Type() || held.Mode().Perm() != info.Mode().Perm() || (held.Mode().IsRegular() && held.Size() != info.Size()) {
		return targetImage{}, ErrStalePreviewTargetChanged
	}
	image := targetImage{Mode: held.Mode().Perm()}
	image.Xattrs, err = layeredfs.FileXattrs(file)
	if err != nil {
		return image, err
	}
	if held.IsDir() {
		if managedFolder(held) {
			image.identity, _, err = targetFileIdentityAndLinks(file, held)
		}
		if err != nil {
			return image, err
		}
		if _, err := file.ReadDir(-1); err != nil {
			return image, err
		}
		image.Kind = layeredfs.EntryDirectory
		return image, nil
	}
	image.Kind = layeredfs.EntryRegular
	image.Size = held.Size()
	image.identity, image.links, err = targetFileIdentityAndLinks(file, held)
	if err != nil {
		return image, err
	}
	image.HardLinkGroup = image.identity
	sha, err := captureRegularBody(txn.dir, txn.originalsDir(), txn.keepOriginals, file, held)
	if err != nil {
		return image, err
	}
	image.SHA256 = sha
	return image, nil
}

func captureRegularBody(txnDir, originalsDir string, keepOriginals bool, file *os.File, held fs.FileInfo) (string, error) {
	h := sha256.New()
	n, err := io.Copy(h, file)
	if err != nil {
		return "", err
	}
	if n != held.Size() {
		return "", ErrStalePreviewTargetChanged
	}
	after, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(held, after) || after.Mode().Perm() != held.Mode().Perm() || after.Size() != held.Size() || !after.ModTime().Equal(held.ModTime()) {
		return "", ErrStalePreviewTargetChanged
	}
	sha := hex.EncodeToString(h.Sum(nil))
	if keepOriginals {
		if _, statErr := os.Stat(filepath.Join(originalsDir, sha)); statErr != nil {
			if _, err := file.Seek(0, io.SeekStart); err != nil {
				return "", err
			}
			if _, err := fseffect.Replace(fseffect.ReplaceRequest{
				Location: fseffect.Location{Root: txnDir, Rel: filepath.Join("originals", sha)},
				Source:   file,
				Mode:     0o600,
				DirMode:  0o750,
				BeforeCommit: func(_ fseffect.Target, copied fseffect.Result) error {
					if copied.SHA256 != sha {
						return ErrStalePreviewTargetChanged
					}
					return nil
				},
			}); err != nil {
				return "", err
			}
			afterCopy, err := file.Stat()
			if err != nil {
				return "", err
			}
			if !os.SameFile(held, afterCopy) || afterCopy.Mode().Perm() != held.Mode().Perm() || afterCopy.Size() != held.Size() || !afterCopy.ModTime().Equal(held.ModTime()) {
				return "", ErrStalePreviewTargetChanged
			}
		}
	}
	return sha, nil
}

func (ch PlannedChange) streamFileDigest() (string, int64, error) {
	f, err := ch.openSource()
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// inOtherSpelling reports that the project lists path, or a folder above it, in the spelling of
// another target.
func (txn *Transaction) inOtherSpelling(root *targetRoot, path layeredfs.QualifiedPath) (bool, error) {
	if len(txn.respelled) == 0 {
		return false, nil
	}
	differs := func(path layeredfs.QualifiedPath) (bool, error) {
		if !txn.respelled[path] {
			return false, nil
		}
		at, err := root.entry(path.Rel)
		if err != nil {
			return false, err
		}
		defer at.close()
		if at.parent == nil {
			return true, nil
		}
		names, err := at.parent.names(".")
		return !slices.Contains(names, filepath.Base(path.Rel)), err
	}
	for folder := range foldersAbove(path) {
		if other, err := differs(folder); err != nil || other {
			return other, err
		}
	}
	return differs(path)
}

// A metadata edit needs only the named entry. A replacement also needs
// every descendant, even if the folder was recorded by an earlier edit.
func (txn *Transaction) captureScope(path layeredfs.QualifiedPath, images map[layeredfs.QualifiedPath]targetImage, tree bool) error {
	image, found := images[path]
	if !found {
		var err error
		image, err = txn.captureTarget(path)
		if err != nil {
			return err
		}
		images[path] = image
	}
	if !tree || image.Kind != layeredfs.EntryDirectory {
		return nil
	}
	root, err := txn.targets.openTargetRoot(path.RootID)
	if err != nil {
		return err
	}
	entries, err := root.openEntry(path.Rel)
	if err != nil {
		_ = root.Close()
		return err
	}
	children, err := entries.ReadDir(-1)
	_ = entries.Close()
	_ = root.Close()
	if err != nil {
		return err
	}
	for _, child := range children {
		next := layeredfs.QualifiedPath{RootID: path.RootID, Rel: filepath.Join(path.Rel, child.Name())}
		if err := txn.captureScope(next, images, true); err != nil {
			return err
		}
	}
	return nil
}

// addTargets records undo for every path these changes touch, durably before any of them happens.
func (txn *Transaction) addTargets(changes []PlannedChange, names *targetNames) error {
	if err := txn.reach(StepRecordingTargets, ""); err != nil {
		return err
	}
	txn.keepOriginals = true
	defer func() { txn.keepOriginals = false }()
	before := make(map[layeredfs.QualifiedPath]targetImage, len(changes))
	parents := map[layeredfs.QualifiedPath]targetImage{}
	for _, change := range changes {
		if err := txn.captureScope(change.Path, before, removesTree(change.Action)); err != nil {
			return err
		}
		if before[change.Path].Kind != layeredfs.EntryAbsent {
			if err := names.refuseUnlisted(change.Path); err != nil {
				return err
			}
		}
		// Record parents created implicitly by MkdirAll, without capturing unrelated trees.
		for parent := filepath.Dir(change.Path.Rel); parent != "."; parent = filepath.Dir(parent) {
			path := layeredfs.QualifiedPath{RootID: change.Path.RootID, Rel: parent}
			if _, known := before[path]; known {
				continue
			}
			current, err := txn.captureTarget(path)
			if err != nil {
				return err
			}
			if current.Kind != layeredfs.EntryAbsent {
				if current.Kind == layeredfs.EntryDirectory && current.Mode&0700 != 0700 && current.identity != "" {
					parents[path] = current
				}
				break
			}
			before[path] = targetImage{Kind: layeredfs.EntryAbsent}
		}
	}
	for path, img := range parents {
		if _, explicit := before[path]; explicit {
			delete(parents, path)
		} else {
			before[path] = img
		}
	}
	after := make(map[layeredfs.QualifiedPath]targetImage, len(before))
	for path, img := range before {
		img.HardLinkGroup, img.HardLinkSource, img.RetainedSlot = "", nil, ""
		after[path] = img
	}
	// A target that a change takes away and a later one makes again is absent in between.
	absent := map[layeredfs.QualifiedPath]bool{}
	for _, change := range changes {
		if err := txn.planTarget(after, change); err != nil {
			return err
		}
		if !removesTree(change.Action) {
			continue
		}
		for path := range after {
			absent[path] = absent[path] || path == change.Path || isBeneath(path, change.Path)
		}
	}
	prior := func(path layeredfs.QualifiedPath) []targetImage {
		if absent[path] && before[path].Kind != layeredfs.EntryAbsent && after[path].Kind != layeredfs.EntryAbsent {
			return []targetImage{{Kind: layeredfs.EntryAbsent}}
		}
		return nil
	}
	paths := slices.SortedFunc(maps.Keys(after), func(a, b layeredfs.QualifiedPath) int { return strings.Compare(pathKey(a), pathKey(b)) })
	if err := txn.declareSlots(paths, before); err != nil {
		return err
	}
	retained := map[string]retainedLink{}
	for idx, path := range paths {
		image := before[path]
		if image.Kind == layeredfs.EntryRegular {
			if err := txn.retainFirstLink(path, &image, idx, after, retained); err != nil {
				return err
			}
			if err := txn.reach(StepOriginalRetained, pathKey(path)); err != nil {
				return err
			}
		}
		txn.index[path] = idx
		_, parent := parents[path]
		target := targetUndo{Path: path, Before: image, After: after[path], Prior: prior(path), ParentOnly: parent}
		target.recordOpenModes()
		txn.journal.Targets = append(txn.journal.Targets, target)
	}
	txn.journal.PendingSlots = nil
	return txn.saveJournal(txn.journal)
}

// declareSlots names the links about to exist, so a crash before the journal adopts them leaves
// entries recovery knows are this transaction's and not foreign.
func (txn *Transaction) declareSlots(paths []layeredfs.QualifiedPath, before map[layeredfs.QualifiedPath]targetImage) error {
	txn.journal.PendingSlots = nil
	for i, path := range paths {
		if before[path].Kind == layeredfs.EntryRegular {
			txn.journal.PendingSlots = append(txn.journal.PendingSlots, targetSlot(i))
		}
	}
	if len(txn.journal.PendingSlots) == 0 {
		return nil
	}
	return txn.saveJournal(txn.journal)
}

func targetSlot(idx int) string { return fmt.Sprintf("slot-%06d", idx) }

// retainedLink is the path that restores a link group's inode, and the slot that keeps it.
type retainedLink struct {
	source layeredfs.QualifiedPath
	slot   string
}

// retainFirstLink keeps the original inode for the first path of each link group; its aliases
// restore from that path.
func (txn *Transaction) retainFirstLink(path layeredfs.QualifiedPath, image *targetImage, idx int, after map[layeredfs.QualifiedPath]targetImage, retained map[string]retainedLink) error {
	key := path.RootID + "\x00" + image.identity
	if first, found := retained[key]; found {
		image.HardLinkSource, image.RetainedSlot = &first.source, first.slot
		return nil
	}
	slot, err := txn.retainTargetInode(path, *image, idx, after)
	if err != nil {
		return err
	}
	image.RetainedSlot = slot
	retained[key] = retainedLink{source: path, slot: slot}
	if slot == "" && image.links <= 1 {
		// Restored from its original bytes, this path can no longer match the old inode.
		image.HardLinkGroup = ""
	}
	return nil
}

func (txn *Transaction) planTarget(images map[layeredfs.QualifiedPath]targetImage, ch PlannedChange) error {
	if ch.Action == ActionNoop {
		return nil
	}
	if removesTree(ch.Action) {
		for path := range images {
			if path.RootID == ch.Path.RootID && (path.Rel == ch.Path.Rel || strings.HasPrefix(path.Rel, ch.Path.Rel+string(filepath.Separator))) {
				images[path] = targetImage{Kind: layeredfs.EntryAbsent}
			}
		}
	}
	next := targetImage{}
	switch ch.Action {
	case ActionDelete:
		next.Kind = layeredfs.EntryAbsent
	case ActionMkdir, ActionReplaceWithDirectory:
		next = images[ch.Path]
		next.Kind = layeredfs.EntryDirectory
		next.Size = 0
		next.Mode = ch.Mode.Perm()
		next.Xattrs = cloneXattrs(ch.Xattrs)
	case ActionWriteRegular, ActionReplaceDirWithRegular:
		if ch.SourcePath != "" {
			sha, size := ch.MergedSHA256, ch.SourceSize
			if sha == "" {
				var err error
				sha, size, err = ch.streamFileDigest()
				if err != nil {
					return err
				}
			}
			mode := ch.Mode
			if mode == 0 {
				mode = 0644
			}
			next = targetImage{Kind: layeredfs.EntryRegular, Mode: mode.Perm(), SHA256: sha, Size: size, Xattrs: cloneXattrs(ch.Xattrs)}
			break
		}
		body := ch.MergedBytes
		if body == nil && ch.MergedSHA256 != "" {
			var err error
			body, err = txn.targets.store.ReadBlob(ch.MergedSHA256)
			if err != nil {
				return err
			}
		}
		next = targetImage{Kind: layeredfs.EntryRegular, body: body, Mode: ch.Mode.Perm(), SHA256: sha256Hex(body), Size: int64(len(body)), Xattrs: cloneXattrs(ch.Xattrs)}
	case ActionSymlink:
		next = targetImage{Kind: layeredfs.EntrySymlink, LinkTarget: ch.LinkTarget}
	case ActionHardLink:
		if ch.HardLinkSource == nil || ch.HardLinkSource.RootID != ch.Path.RootID {
			return fmt.Errorf("checkpoint: invalid hard-link source")
		}
		var found bool
		next, found = images[*ch.HardLinkSource]
		if !found {
			var err error
			next, err = txn.captureTarget(*ch.HardLinkSource)
			if err != nil {
				return err
			}
		}
		if next.Kind != layeredfs.EntryRegular {
			return fmt.Errorf("checkpoint: hard-link source is not regular")
		}
	default:
		return fmt.Errorf("checkpoint: unsupported promotion action %q", ch.Action)
	}
	images[ch.Path] = next
	if ch.Action != ActionDelete {
		for parent := filepath.Dir(ch.Path.Rel); parent != "."; parent = filepath.Dir(parent) {
			path := layeredfs.QualifiedPath{RootID: ch.Path.RootID, Rel: parent}
			if old, found := images[path]; found && old.Kind == layeredfs.EntryAbsent {
				images[path] = targetImage{Kind: layeredfs.EntryDirectory, Mode: 0755}
			}
		}
	}
	return nil
}

func (txn *Transaction) restoreTargets(targets []targetUndo) error {
	ordered := slices.Clone(targets)
	slices.SortFunc(ordered, func(a, b targetUndo) int { return len(b.Path.Rel) - len(a.Path.Rel) })
	// Remove only recorded entries, never an unobserved child added concurrently.
	for _, target := range ordered {
		current, err := txn.captureTarget(target.Path)
		if err != nil {
			return err
		}
		if sameTarget(current, target.Before) && txn.targetMatchesBeforeInode(target, current) {
			continue
		}
		if target.Before.HardLinkSource != nil && current.Kind == layeredfs.EntryAbsent {
			continue
		}
		if !target.holds(current) {
			return fmt.Errorf("checkpoint: target changed during recovery: %s", pathKey(target.Path))
		}
		if current.Kind != layeredfs.EntryAbsent && (target.Before.Kind == layeredfs.EntryAbsent || target.Before.Kind == "" || current.Kind != target.Before.Kind) {
			if err := txn.removeTargetEntry(target.Path); err != nil {
				return err
			}
		}
	}
	slices.Reverse(ordered)
	for _, target := range ordered {
		before := target.Before
		if before.Kind == layeredfs.EntryAbsent || before.Kind == "" || before.HardLinkSource != nil {
			continue
		}
		if before.Kind == layeredfs.EntryRegular {
			if err := txn.restoreRegularTarget(target); err != nil {
				return err
			}
			continue
		}
		change := PlannedChange{Path: target.Path, Mode: before.Mode, Xattrs: before.Xattrs}
		switch before.Kind {
		case layeredfs.EntryDirectory:
			change.Action = ActionMkdir
			change.Mode = before.Mode.Perm() | 0o700
		case layeredfs.EntrySymlink:
			change.Action = ActionSymlink
			change.LinkTarget = before.LinkTarget
		default:
			return ErrInvalidManifest
		}
		current, err := txn.captureTarget(target.Path)
		if err != nil {
			return err
		}
		if before.Kind == layeredfs.EntrySymlink && sameTarget(current, before) {
			continue
		}
		if err := txn.targets.applyPlannedChange(change); err != nil {
			return err
		}
	}
	if err := txn.restoreHardLinks(targets); err != nil {
		return err
	}
	return txn.finalizeRestoredDirectories(ordered)
}
