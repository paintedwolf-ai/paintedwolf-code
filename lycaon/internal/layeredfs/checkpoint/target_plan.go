package checkpoint

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// ErrSharedTarget refuses two different changes to one place in the target.
const ErrSharedTarget Error = "checkpoint: two different changes to one target"

// SharedTarget is one place in the target that two different changes reach by two paths.
type SharedTarget struct {
	First, Second layeredfs.QualifiedPath
	// Inside means that Second is not the same place but lies in the folder First takes away.
	Inside bool
}

// SharedTargetSide is a shared target as one of its two paths meets it.
type SharedTargetSide struct {
	Path, Other layeredfs.QualifiedPath
	Cause       ConflictCause
}

// Sides gives both paths of a shared target, each with its cause and the other path.
func (target SharedTarget) Sides() [2]SharedTargetSide {
	atFirst, atSecond := CauseSamePlace, CauseSamePlace
	if target.Inside {
		atFirst, atSecond = CauseTakesFolder, CauseInTakenFolder
	}
	return [2]SharedTargetSide{
		{Path: target.First, Other: target.Second, Cause: atFirst},
		{Path: target.Second, Other: target.First, Cause: atSecond},
	}
}

// FindSharedTargets reports the changes a transaction over roots would refuse with ErrSharedTarget.
func FindSharedTargets(roots map[string]string, changes []PlannedChange) ([]SharedTarget, error) {
	tree := &promotionTargets{roots: roots}
	tree.holdRoots()
	defer tree.releaseRoots()
	plan := newTargetPlan(tree, nil)
	if err := plan.placeAll(changes); err != nil {
		return nil, err
	}
	shared := plan.sharedTargets()
	return shared, plan.names.unknown
}

// targetPlan gives every change of a landing one name for its target: where the target lies once
// the changes before it are in place, in the innermost root that holds it and in the spelling the
// project has. Two names are one place when the folders they go through take them for one. A target's
// own last component is never followed, so a change to a link names the link.
type targetPlan struct {
	plane     confine.ControlPlane
	locations map[string]string
	tree      *promotionTargets
	names     *targetNames
	rootIDs   map[string]string
	// outer is where a root lies in the nearest root around it, and inner is the way back.
	outer map[string]layeredfs.QualifiedPath
	inner places[string]

	current map[layeredfs.QualifiedPath]currentFolder
	placed  []placedChange
	at      places[int]
	removed places[int]
	shared  []SharedTarget
}

type placedChange struct {
	asked  layeredfs.QualifiedPath
	source *layeredfs.QualifiedPath
	change PlannedChange
}

// currentFolder is what is now where a path needs a folder: a link and where it leads, or something
// else that nothing can be in.
type currentFolder struct {
	link      string
	blocks    bool
	directory bool
}

// newTargetPlan names each root by the first ID that names its folder.
func newTargetPlan(tree *promotionTargets, approvedWritePaths []string) *targetPlan {
	plan := &targetPlan{
		plane: confine.CurrentControlPlane().WithApprovedWritePaths(approvedWritePaths), locations: map[string]string{},
		tree: tree, names: newTargetNames(tree), rootIDs: map[string]string{}, outer: map[string]layeredfs.QualifiedPath{}, inner: places[string]{},
		current: map[layeredfs.QualifiedPath]currentFolder{}, at: places[int]{}, removed: places[int]{},
	}
	type rootFolder struct {
		id, location string
		info         fs.FileInfo
	}
	var folders []rootFolder
	at := func(location string) (string, bool) {
		info, err := os.Stat(location)
		for _, folder := range folders {
			if folder.location == location || (err == nil && folder.info != nil && os.SameFile(folder.info, info)) {
				return folder.id, true
			}
		}
		return "", false
	}
	for _, id := range slices.Sorted(maps.Keys(tree.roots)) {
		location := tree.roots[id]
		if resolved, ok := fspath.CanonicalExistingPath(location); ok {
			location = resolved
			plan.locations[id] = resolved
		}
		if known, seen := at(location); seen {
			plan.rootIDs[id] = known
			continue
		}
		info, _ := os.Stat(location)
		plan.rootIDs[id] = id
		folders = append(folders, rootFolder{id, location, info})
	}
	if len(folders) < 2 {
		return plan
	}
	for _, folder := range folders {
		for around, rel := filepath.Dir(folder.location), filepath.Base(folder.location); around != filepath.Dir(around); around, rel = filepath.Dir(around), filepath.Join(filepath.Base(around), rel) {
			if id, nested := at(around); nested {
				plan.outer[folder.id] = layeredfs.QualifiedPath{RootID: id, Rel: rel}
				plan.inner.set(plan, plan.outer[folder.id], folder.id)
				break
			}
		}
	}
	return plan
}

// beforeChanges is the plan of the project as it is now, with what is known of it so far.
func (p *targetPlan) beforeChanges() *targetPlan {
	now := *p
	now.placed, now.shared = nil, nil
	now.at, now.removed = places[int]{}, places[int]{}
	return &now
}

// rooted names path's root by the ID that the plan uses for its folder.
func (p *targetPlan) rooted(path layeredfs.QualifiedPath) layeredfs.QualifiedPath {
	if id, known := p.rootIDs[path.RootID]; known {
		path.RootID = id
	}
	return path
}

// respells reports two paths of one root that can be one place only by their spelling.
func respells(a, b layeredfs.QualifiedPath) bool { return a.RootID == b.RootID && a.Rel != b.Rel }

// oldSpellingsFirst moves the deletion of an old spelling before the item that uses the new one.
// samePlace compares two paths whose loosest forms are equal.
func oldSpellingsFirst[T any](items []T, path func(T) layeredfs.QualifiedPath, deletes func(T) bool, samePlace func(a, b layeredfs.QualifiedPath) bool) []T {
	live := map[layeredfs.QualifiedPath][]int{}
	for i, item := range items {
		if !deletes(item) {
			live[loosely(path(item))] = append(live[loosely(path(item))], i)
		}
	}
	old := map[int][]T{}
	moved := map[int]bool{}
	for i, item := range items {
		if !deletes(item) {
			continue
		}
		for _, now := range live[loosely(path(item))] {
			if respells(path(item), path(items[now])) && samePlace(path(item), path(items[now])) {
				old[now], moved[i] = append(old[now], item), true
				break
			}
		}
	}
	if len(moved) == 0 {
		return items
	}
	ordered := make([]T, 0, len(items))
	for i, item := range items {
		if !moved[i] {
			ordered = append(append(ordered, old[i]...), item)
		}
	}
	return ordered
}

// EntriesInLandingOrder are the manifest's entries in the order that writes them well on a volume
// that takes two spellings for one name.
func (m Manifest) EntriesInLandingOrder() []ManifestEntry {
	return oldSpellingsFirst(m.Entries,
		func(entry ManifestEntry) layeredfs.QualifiedPath { return entry.Path },
		func(entry ManifestEntry) bool { return entry.Deleted || entry.Kind == layeredfs.EntryAbsent },
		func(_, _ layeredfs.QualifiedPath) bool { return true })
}

// placeAll places changes in order.
func (p *targetPlan) placeAll(changes []PlannedChange) error {
	ordered := oldSpellingsFirst(changes,
		func(change PlannedChange) layeredfs.QualifiedPath { return change.Path },
		func(change PlannedChange) bool { return change.Action == ActionDelete }, p.names.samePlace)
	for _, change := range ordered {
		if err := p.place(change); err != nil {
			return err
		}
	}
	return nil
}

// place names a change and takes it into account for the changes after it.
func (p *targetPlan) place(change PlannedChange) error {
	asked := change.Path
	var err error
	// A removal names an entry of the project that was reviewed. A new
	// link cannot move that removal into a different folder.
	lookup := p
	if change.Action == ActionDelete {
		lookup = p.beforeChanges()
	}
	if change.Path, err = lookup.resolve(asked); err != nil {
		return err
	}
	// Setting an existing folder's mode leaves its contents in place.
	if change.Action != ActionNoop && p.targetDenial(change.Path, change.Action == ActionMkdir) != confine.LandingTargetAllowed {
		return fmt.Errorf("%w: %s", layeredfs.ErrInvalidRoot, pathKey(asked))
	}
	originalSource := change.HardLinkSource
	if change.HardLinkSource != nil {
		source, err := p.locate(*change.HardLinkSource)
		if err != nil {
			return err
		}
		change.HardLinkSource = &source
	}
	linksToItself := change.Action == ActionHardLink && change.HardLinkSource != nil && *change.HardLinkSource == change.Path
	if change.Action == ActionNoop || linksToItself {
		return nil
	}
	if i, known := p.at.find(p, change.Path); known {
		earlier := &p.placed[i]
		renamed := earlier.change.Action == ActionDelete && change.Action != ActionDelete && respells(earlier.asked, asked) && p.names.samePlace(p.rooted(earlier.asked), p.rooted(asked))
		switch {
		case renamed && earlier.change.Path == change.Path:
			// The project has the new spelling already.
			earlier.asked, earlier.change, earlier.source = asked, replacingTree(change), originalSource
			return nil
		case renamed:
		case sameOutcome(earlier.change, change):
			return nil
		default:
			p.shared = append(p.shared, SharedTarget{First: earlier.asked, Second: asked})
			return nil
		}
	}
	if change.Action == ActionDelete {
		if _, err := p.currentAt(change.Path); err != nil {
			return err
		}
	}
	p.at.set(p, change.Path, len(p.placed))
	if removesTree(change.Action) {
		p.removed.set(p, change.Path, len(p.placed))
	}
	p.placed = append(p.placed, placedChange{asked: asked, source: originalSource, change: change})
	return nil
}

// changes are the placed changes under their targets' names, each target once. A folder removal
// takes its reviewed descendants with it, including across nested roots.
func (p *targetPlan) changes() []PlannedChange {
	out := make([]PlannedChange, 0, len(p.placed))
	for _, placed := range p.placed {
		if placed.change.Action == ActionDelete && p.removedAbove(placed.change.Path) {
			continue
		}
		out = append(out, placed.change)
	}
	return out
}

// respellings are the targets that two changes name in two spellings.
func (p *targetPlan) respellings() []layeredfs.QualifiedPath {
	var out []layeredfs.QualifiedPath
	for _, placed := range p.placed {
		i, _ := p.at.find(p, placed.change.Path)
		if latest := p.placed[i].change.Path; latest != placed.change.Path {
			out = append(out, placed.change.Path, latest)
		}
	}
	return out
}

// sharedTargets also reports a folder that one change removes while another, by a different path,
// leaves something in it.
func (p *targetPlan) sharedTargets() []SharedTarget {
	shared := slices.Clone(p.shared)
	for _, placed := range p.placed {
		if placed.change.Action == ActionDelete {
			continue
		}
		if link, ok := p.barrierAboveChange(placed); ok {
			shared = append(shared, SharedTarget{First: link, Second: placed.asked, Inside: true})
			continue
		}
		for folder := range p.foldersAbove(placed.change.Path) {
			i, removed := p.removed.find(p, folder)
			if removed && !p.askedBeneath(placed.asked, p.placed[i].asked) {
				shared = append(shared, SharedTarget{First: p.placed[i].asked, Second: placed.asked, Inside: true})
			}
		}
	}
	return shared
}

// Inspect both spellings: a child placed before the link can already
// have been resolved through another folder in the original project.
func (p *targetPlan) barrierAboveChange(placed placedChange) (layeredfs.QualifiedPath, bool) {
	for _, path := range []*layeredfs.QualifiedPath{&placed.asked, &placed.change.Path, placed.source, placed.change.HardLinkSource} {
		if path == nil {
			continue
		}
		for folder := range p.foldersAbove(*path) {
			if i, ok := p.at.find(p, folder); ok {
				parent := p.placed[i]
				if parent.change.Action == ActionSymlink || parent.change.Action == ActionDelete && p.current[parent.change.Path].directory {
					return parent.asked, true
				}
			}
		}
	}
	return layeredfs.QualifiedPath{}, false
}

// askedBeneath reports that a change asks for a path in the folder that another asks for.
func (p *targetPlan) askedBeneath(path, folder layeredfs.QualifiedPath) bool {
	path, folder = p.rooted(path), p.rooted(folder)
	for above := range foldersAbove(path) {
		if p.names.samePlace(above, folder) {
			return true
		}
	}
	return false
}

// blocked reports a folder above path that is something else once the placed changes are made.
func (p *targetPlan) blocked(path layeredfs.QualifiedPath) (folder layeredfs.QualifiedPath, blocked bool, err error) {
	for folder := range p.foldersAbove(path) {
		if i, known := p.at.find(p, folder); known {
			switch p.placed[i].change.Action {
			case ActionWriteRegular, ActionReplaceDirWithRegular, ActionHardLink:
				return folder, true, nil
			case ActionNoop, ActionDelete, ActionMkdir, ActionReplaceWithDirectory, ActionSymlink:
			}
			return folder, false, nil
		}
		if p.removedAbove(folder) {
			continue
		}
		if current, err := p.currentAt(folder); err != nil || current.blocks {
			return folder, current.blocks, err
		}
	}
	return path, false, nil
}

// locate follows the links among a path's folders and refuses protected targets.
func (p *targetPlan) locate(path layeredfs.QualifiedPath) (layeredfs.QualifiedPath, error) {
	target, err := p.resolve(path)
	if err != nil {
		return path, err
	}
	// Folder links and changes earlier in this plan determine the actual
	// destination. A final link is itself the entry being replaced.
	if p.targetDenial(target, true) != confine.LandingTargetAllowed {
		return path, fmt.Errorf("%w: %s", layeredfs.ErrInvalidRoot, pathKey(path))
	}
	return target, nil
}

// targetDenial classifies whether writing to a resolved target entry is denied.
func (p *targetPlan) targetDenial(target layeredfs.QualifiedPath, allowAncestorMkdir bool) confine.LandingTargetDenial {
	root, ok := p.locations[target.RootID]
	if !ok {
		return confine.LandingTargetHostStorage
	}
	return p.plane.ClassifyLandingTarget(filepath.Join(root, target.Rel), allowAncestorMkdir)
}

// resolve follows the links among a path's folders. What does not exist yet keeps its spelling.
func (p *targetPlan) resolve(path layeredfs.QualifiedPath) (layeredfs.QualifiedPath, error) {
	rootID, known := p.rootIDs[path.RootID]
	if !known {
		return path, layeredfs.ErrInvalidRoot
	}
	const maxLinks = 255
	folder := layeredfs.QualifiedPath{RootID: rootID, Rel: "."}
	ahead := strings.Split(filepath.Dir(path.Rel), string(filepath.Separator))
	for followed := 0; len(ahead) > 0; {
		part := ahead[0]
		ahead = ahead[1:]
		if part == "" || part == "." {
			continue
		}
		next := layeredfs.QualifiedPath{RootID: rootID, Rel: filepath.Join(folder.Rel, part)}
		if !filepath.IsLocal(next.Rel) {
			return path, fmt.Errorf("%w: the folder of %s is outside its root", layeredfs.ErrInvalidRoot, pathKey(path))
		}
		if part == ".." {
			folder = next
			continue
		}
		link, err := p.linkAt(p.innermost(next))
		if err != nil {
			return path, err
		}
		if link == "" {
			if folder, err = p.spelled(next); err != nil {
				return path, err
			}
			continue
		}
		if filepath.IsAbs(link) {
			return path, fmt.Errorf("%w: the folder of %s is outside its root", layeredfs.ErrInvalidRoot, pathKey(path))
		}
		if followed++; followed > maxLinks {
			return path, fmt.Errorf("%w: %s", syscall.ELOOP, pathKey(path))
		}
		ahead = append(strings.Split(link, string(filepath.Separator)), ahead...)
	}
	target, err := p.spelled(layeredfs.QualifiedPath{RootID: rootID, Rel: filepath.Join(folder.Rel, filepath.Base(path.Rel))})
	if err != nil {
		return path, err
	}
	target = p.innermost(target)
	if _, ok := p.locations[target.RootID]; !ok {
		return path, fmt.Errorf("%w: %s", layeredfs.ErrInvalidRoot, pathKey(path))
	}
	return target, nil
}

// innermost names a path by the innermost root around it. A root's own folder belongs to the root
// around that.
func (p *targetPlan) innermost(path layeredfs.QualifiedPath) layeredfs.QualifiedPath {
	if len(p.inner) == 0 {
		return path
	}
	parts := strings.Split(path.Rel, string(filepath.Separator))
	for i := 1; i < len(parts); i++ {
		if id, nested := p.inner.find(p, layeredfs.QualifiedPath{RootID: path.RootID, Rel: filepath.Join(parts[:i]...)}); nested {
			return p.innermost(layeredfs.QualifiedPath{RootID: id, Rel: filepath.Join(parts[i:]...)})
		}
	}
	return path
}

// foldersAbove goes on from a root to the folders of the root around it.
func (p *targetPlan) foldersAbove(path layeredfs.QualifiedPath) func(yield func(layeredfs.QualifiedPath) bool) {
	return func(yield func(layeredfs.QualifiedPath) bool) {
		path = p.rooted(path)
		for {
			for folder := range foldersAbove(path) {
				if !yield(folder) {
					return
				}
			}
			outer, nested := p.outer[path.RootID]
			if !nested || !yield(outer) {
				return
			}
			path = outer
		}
	}
}

// removedAbove reports that a placed change takes away a folder path lies in.
func (p *targetPlan) removedAbove(path layeredfs.QualifiedPath) bool {
	for folder := range p.foldersAbove(path) {
		if _, removed := p.removed.find(p, folder); removed {
			return true
		}
	}
	return false
}

// spelled gives the last component of a path the spelling its place has once the placed changes
// are made. A free place takes the spelling asked for.
func (p *targetPlan) spelled(path layeredfs.QualifiedPath) (layeredfs.QualifiedPath, error) {
	inner := p.innermost(path)
	if i, known := p.at.find(p, inner); known {
		if change := p.placed[i].change; change.Action != ActionDelete {
			path.Rel = filepath.Join(filepath.Dir(path.Rel), filepath.Base(change.Path.Rel))
		}
		return path, nil
	}
	if p.removedAbove(inner) {
		return path, nil
	}
	return p.names.present(path)
}

// Only an existing project link can be traversed. A new link and
// a write beneath it conflict, in either placement order.
func (p *targetPlan) linkAt(path layeredfs.QualifiedPath) (string, error) {
	if _, known := p.at.find(p, path); known {
		return "", nil
	}
	if p.removedAbove(path) {
		return "", nil
	}
	current, err := p.currentAt(path)
	return current.link, err
}

// currentAt is what is at path now, as a folder above something else.
func (p *targetPlan) currentAt(path layeredfs.QualifiedPath) (currentFolder, error) {
	if current, known := p.current[path]; known {
		return current, nil
	}
	root, err := p.tree.openTargetRoot(path.RootID)
	if err != nil {
		return currentFolder{}, err
	}
	defer func() { _ = root.Close() }()
	var current currentFolder
	info, err := root.Lstat(path.Rel)
	switch {
	case isAbsent(err), errors.Is(err, fs.ErrPermission):
		// What is in a folder that this user cannot enter is unreadable, not a link to follow.
	case err != nil:
		return currentFolder{}, err
	case info.Mode()&fs.ModeSymlink != 0:
		if current.link, err = root.Readlink(path.Rel); err != nil {
			return currentFolder{}, err
		}
	default:
		current.directory = info.IsDir()
		current.blocks = !current.directory
	}
	p.current[path] = current
	return current, nil
}

// isAbsent reports that nothing is at the path that err is about.
func isAbsent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// replacesLinkAbove reports that a placed change puts something else where a link among path's
// folders is now, so nothing exists at path yet, whatever the link leads to.
func (p *targetPlan) replacesLinkAbove(path layeredfs.QualifiedPath) (bool, error) {
	for folder := range p.foldersAbove(path) {
		if i, known := p.at.find(p, folder); !known || p.placed[i].change.Action == ActionSymlink {
			continue
		}
		current, err := p.currentAt(folder)
		if err != nil || current.link != "" {
			return err == nil, err
		}
	}
	return false, nil
}

// replacingTree is a change that also takes away whatever its target holds.
func replacingTree(change PlannedChange) PlannedChange {
	switch change.Action {
	case ActionMkdir:
		change.Action = ActionReplaceWithDirectory
	case ActionWriteRegular:
		change.Action = ActionReplaceDirWithRegular
	case ActionNoop, ActionDelete, ActionReplaceWithDirectory, ActionReplaceDirWithRegular, ActionSymlink, ActionHardLink:
	}
	return change
}

func foldersAbove(path layeredfs.QualifiedPath) func(yield func(layeredfs.QualifiedPath) bool) {
	return func(yield func(layeredfs.QualifiedPath) bool) {
		for rel := filepath.Dir(path.Rel); rel != "."; rel = filepath.Dir(rel) {
			if !yield(layeredfs.QualifiedPath{RootID: path.RootID, Rel: rel}) {
				return
			}
		}
	}
}

func isBeneath(path, folder layeredfs.QualifiedPath) bool {
	return path.RootID == folder.RootID && strings.HasPrefix(path.Rel, folder.Rel+string(filepath.Separator))
}

// removesTree reports that an action takes away whatever its target held.
func removesTree(action PlannedActionKind) bool {
	return action == ActionDelete || action == ActionReplaceWithDirectory || action == ActionReplaceDirWithRegular || action == ActionSymlink || action == ActionHardLink
}

func sameOutcome(a, b PlannedChange) bool {
	switch a.Action {
	case ActionWriteRegular, ActionReplaceDirWithRegular:
		return (b.Action == ActionWriteRegular || b.Action == ActionReplaceDirWithRegular) &&
			a.Mode.Perm() == b.Mode.Perm() && a.contentSHA256() == b.contentSHA256() && maps.EqualFunc(a.Xattrs, b.Xattrs, bytes.Equal)
	case ActionMkdir, ActionReplaceWithDirectory:
		return (b.Action == ActionMkdir || b.Action == ActionReplaceWithDirectory) &&
			a.Mode.Perm() == b.Mode.Perm() && maps.EqualFunc(a.Xattrs, b.Xattrs, bytes.Equal)
	case ActionSymlink:
		return b.Action == ActionSymlink && a.LinkTarget == b.LinkTarget
	case ActionHardLink:
		return b.Action == ActionHardLink && a.HardLinkSource != nil && b.HardLinkSource != nil && *a.HardLinkSource == *b.HardLinkSource
	case ActionDelete, ActionNoop:
		return a.Action == b.Action
	default:
		return false
	}
}

func (change PlannedChange) contentSHA256() string {
	if change.MergedBytes == nil && change.MergedSHA256 != "" {
		return change.MergedSHA256
	}
	return sha256Hex(change.MergedBytes)
}
