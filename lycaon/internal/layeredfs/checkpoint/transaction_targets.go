package checkpoint

import (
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
	if beneath, err := txn.beneathLink(root, path); err != nil || beneath {
		return targetImage{Kind: layeredfs.EntryAbsent}, err
	}
	if other, err := txn.inOtherSpelling(root, path); err != nil || other {
		return targetImage{Kind: layeredfs.EntryAbsent}, err
	}
	info, err := root.Lstat(path.Rel)
	if err != nil {
		if isAbsent(err) {
			return targetImage{Kind: layeredfs.EntryAbsent}, nil
		}
		return targetImage{}, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		link, err := root.Readlink(path.Rel)
		if err != nil {
			return targetImage{}, err
		}
		return targetImage{Kind: layeredfs.EntrySymlink, LinkTarget: link}, nil
	}
	if !info.Mode().IsRegular() && !info.Mode().IsDir() {
		return targetImage{}, fmt.Errorf("checkpoint: unsupported target entry type %s", info.Mode())
	}
	file, err := root.Open(path.Rel)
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
	image.Xattrs, err = readFileXattrs(file)
	if err != nil {
		return image, err
	}
	if held.IsDir() {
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
	body, err := io.ReadAll(file)
	if err != nil {
		return image, err
	}
	if int64(len(body)) != held.Size() {
		return image, ErrStalePreviewTargetChanged
	}
	after, err := file.Stat()
	if err != nil {
		return image, err
	}
	if !os.SameFile(held, after) || after.Mode().Perm() != held.Mode().Perm() || after.Size() != held.Size() || !after.ModTime().Equal(held.ModTime()) {
		return image, ErrStalePreviewTargetChanged
	}
	image.SHA256 = sha256Hex(body)
	if txn.keepOriginals {
		if err := writeAtomicJSONOrText(txn.dir, filepath.Join("originals", image.SHA256), body, 0o600); err != nil {
			return image, err
		}
	}
	return image, nil
}

// captureNoted notes the entry before it reads it, so that a save while it is read is a change too.
func (txn *Transaction) captureNoted(path layeredfs.QualifiedPath) (targetImage, fseffect.Noted, error) {
	root, err := txn.targets.openTargetRoot(path.RootID)
	if err != nil {
		return targetImage{}, fseffect.Noted{}, err
	}
	defer func() { _ = root.Close() }()
	noted, err := fseffect.Note(root.root, path.Rel)
	if err != nil {
		return targetImage{}, noted, err
	}
	image, err := txn.captureTarget(path)
	return image, noted, err
}

// beneathLink reports that a link this transaction replaces is still in place above path.
func (txn *Transaction) beneathLink(root *targetRoot, path layeredfs.QualifiedPath) (bool, error) {
	for folder := range foldersAbove(path) {
		if !txn.links[folder] {
			continue
		}
		info, err := root.Lstat(folder.Rel)
		if isAbsent(err) {
			continue
		}
		if err != nil || info.Mode()&fs.ModeSymlink != 0 {
			return err == nil, err
		}
	}
	return false, nil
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
		names, err := root.names(filepath.Dir(path.Rel))
		return !slices.Contains(names, filepath.Base(path.Rel)), err
	}
	for folder := range foldersAbove(path) {
		if other, err := differs(folder); err != nil || other {
			return other, err
		}
	}
	return differs(path)
}

func (txn *Transaction) captureTree(path layeredfs.QualifiedPath, images map[layeredfs.QualifiedPath]targetImage) error {
	if _, found := images[path]; found {
		return nil
	}
	image, err := txn.captureTarget(path)
	if err != nil {
		return err
	}
	images[path] = image
	if image.Kind == layeredfs.EntrySymlink && txn.keepOriginals {
		txn.links[path] = true
	}
	if image.Kind != layeredfs.EntryDirectory {
		return nil
	}
	root, err := txn.targets.openTargetRoot(path.RootID)
	if err != nil {
		return err
	}
	entries, err := root.Open(path.Rel)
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
		if err := txn.captureTree(next, images); err != nil {
			return err
		}
	}
	return nil
}

// addTargets records undo for every path these changes touch, durably before any of them happens.
func (txn *Transaction) addTargets(changes []PlannedChange, names *targetNames) error {
	txn.keepOriginals = true
	defer func() { txn.keepOriginals = false }()
	before := make(map[layeredfs.QualifiedPath]targetImage, len(changes))
	for _, change := range changes {
		if err := txn.captureTree(change.Path, before); err != nil {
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
				break
			}
			before[path] = targetImage{Kind: layeredfs.EntryAbsent}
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
		txn.journal.Targets = append(txn.journal.Targets, targetUndo{Path: path, Before: image, After: after[path], Prior: prior(path)})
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
	if ch.Action == ActionDelete || ch.Action == ActionReplaceWithDirectory || ch.Action == ActionReplaceDirWithRegular || ch.Action == ActionSymlink || ch.Action == ActionHardLink {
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
		next.Mode = pickMode(ch.Mode, 0755).Perm()
		next.Xattrs = maps.Clone(next.Xattrs)
		if next.Xattrs == nil {
			next.Xattrs = map[string][]byte{}
		}
		maps.Copy(next.Xattrs, ch.Xattrs)
	case ActionWriteRegular, ActionReplaceDirWithRegular:
		body := ch.MergedBytes
		if body == nil && ch.MergedSHA256 != "" {
			var err error
			body, err = txn.targets.store.ReadBlob(ch.MergedSHA256)
			if err != nil {
				return err
			}
		}
		next = targetImage{Kind: layeredfs.EntryRegular, Mode: pickMode(ch.Mode, 0644).Perm(), SHA256: sha256Hex(body), Size: int64(len(body)), Xattrs: cloneXattrs(ch.Xattrs)}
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
		current, noted, err := txn.captureNoted(target.Path)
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
			if err := txn.removeTargetEntry(target.Path, noted); err != nil {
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
		current, noted, err := txn.captureNoted(target.Path)
		if err != nil {
			return err
		}
		if before.Kind == layeredfs.EntrySymlink && sameTarget(current, before) {
			continue
		}
		if err := txn.targets.applyPlannedChange(change, noted); err != nil {
			return err
		}
	}
	if err := txn.restoreHardLinks(targets); err != nil {
		return err
	}
	return txn.finalizeRestoredDirectories(ordered)
}
