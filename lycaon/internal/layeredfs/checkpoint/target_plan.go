package checkpoint

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// ErrSharedTarget refuses two different changes to one place in the target.
var ErrSharedTarget = errors.New("checkpoint: two different changes to one target")

// SharedTarget is one place in the target that two different changes reach by two paths.
type SharedTarget struct {
	First, Second layeredfs.QualifiedPath
	// Inside means that Second is not the same place but lies in the folder First takes away.
	Inside bool
}

// Messages explain a shared target to whoever decides which change lands: at its first path, given
// the second, and at its second path, given the first.
func (target SharedTarget) Messages(first, second string) (atFirst, atSecond string) {
	if target.Inside {
		return fmt.Sprintf("this takes away the folder that %s is in, which the result also changes", filepath.ToSlash(second)),
			fmt.Sprintf("this is in the folder that the result takes away with %s", filepath.ToSlash(first))
	}
	const same = "in the project this is the same place as %s, which the result changes differently"
	return fmt.Sprintf(same, filepath.ToSlash(second)), fmt.Sprintf(same, filepath.ToSlash(first))
}

// FindSharedTargets reports the changes a transaction over roots would refuse with ErrSharedTarget.
func FindSharedTargets(roots map[string]string, changes []PlannedChange) ([]SharedTarget, error) {
	tree := &promotionTargets{roots: roots}
	tree.holdRoots()
	defer tree.releaseRoots()
	plan := newTargetPlan(tree, map[string]string{})
	if err := plan.placeAll(changes); err != nil {
		return nil, err
	}
	return plan.sharedTargets(), nil
}

// targetPlan gives every change of a landing one name for its target: where the target lies once
// the changes before it are in place, in the innermost root that holds it and in the spelling the
// project has. Two names are one place when the root's volume takes them for one. A target's own
// last component is never followed, so a change to a link names the link.
//
// The maps are keyed by place, see key.
type targetPlan struct {
	tree     *promotionTargets
	rootIDs  map[string]string
	foldings map[string]layeredfs.NameFolding
	// outer is where a root lies in the nearest root around it, and inner is the way back.
	outer map[string]layeredfs.QualifiedPath
	inner map[layeredfs.QualifiedPath]string

	links   map[layeredfs.QualifiedPath]string
	listed  map[layeredfs.QualifiedPath]map[string][]string
	placed  []placedChange
	at      map[layeredfs.QualifiedPath]int
	removed map[layeredfs.QualifiedPath]int
	shared  []SharedTarget
}

type placedChange struct {
	asked  layeredfs.QualifiedPath
	change PlannedChange
}

// newTargetPlan names each root by the first ID that locations holds for its directory, and adds
// the directories it does not hold yet.
func newTargetPlan(tree *promotionTargets, locations map[string]string) *targetPlan {
	plan := &targetPlan{
		tree: tree, rootIDs: map[string]string{}, foldings: map[string]layeredfs.NameFolding{},
		outer: map[string]layeredfs.QualifiedPath{}, inner: map[layeredfs.QualifiedPath]string{},
		links: map[layeredfs.QualifiedPath]string{}, listed: map[layeredfs.QualifiedPath]map[string][]string{},
		at: map[layeredfs.QualifiedPath]int{}, removed: map[layeredfs.QualifiedPath]int{},
	}
	located := map[string]string{}
	for _, id := range slices.Sorted(maps.Keys(tree.roots)) {
		location := tree.roots[id]
		if resolved, err := filepath.EvalSymlinks(location); err == nil {
			location = resolved
		}
		folding := tree.nameFolding(location)
		place := folding.RelKey(location)
		if _, seen := locations[place]; !seen {
			locations[place] = id
		}
		name := locations[place]
		plan.rootIDs[id], plan.foldings[name], located[name] = name, folding, location
	}
	for _, id := range slices.Sorted(maps.Keys(located)) {
		nearest := 0
		for around, location := range located {
			rel, err := filepath.Rel(plan.foldings[around].RelKey(location), plan.foldings[around].RelKey(located[id]))
			if around == id || err != nil || !filepath.IsLocal(rel) || len(location) <= nearest {
				continue
			}
			nearest = len(location)
			depth := strings.Count(rel, string(filepath.Separator)) + 1
			parts := strings.Split(located[id], string(filepath.Separator))
			plan.outer[id] = layeredfs.QualifiedPath{RootID: around, Rel: filepath.Join(parts[len(parts)-depth:]...)}
		}
		if outer, nested := plan.outer[id]; nested {
			plan.inner[plan.key(outer)] = id
		}
	}
	return plan
}

// beforeChanges is the plan of the project as it is now, with what is known of it so far.
func (p *targetPlan) beforeChanges() *targetPlan {
	now := *p
	now.placed, now.shared = nil, nil
	now.at, now.removed = map[layeredfs.QualifiedPath]int{}, map[layeredfs.QualifiedPath]int{}
	return &now
}

// key is the form that every spelling of one place shares.
func (p *targetPlan) key(path layeredfs.QualifiedPath) layeredfs.QualifiedPath {
	if id, known := p.rootIDs[path.RootID]; known {
		path.RootID = id
	}
	path.Rel = p.foldings[path.RootID].RelKey(path.Rel)
	return path
}

// respells reports two paths of one root that can be one place only by their spelling.
func respells(a, b layeredfs.QualifiedPath) bool { return a.RootID == b.RootID && a.Rel != b.Rel }

// oldSpellingsFirst moves the deletion of an old spelling before the item that uses the new one.
func oldSpellingsFirst[T any](items []T, path func(T) layeredfs.QualifiedPath, deletes func(T) bool, key func(layeredfs.QualifiedPath) layeredfs.QualifiedPath) []T {
	live := map[layeredfs.QualifiedPath]layeredfs.QualifiedPath{}
	for _, item := range items {
		if !deletes(item) {
			live[key(path(item))] = path(item)
		}
	}
	old := map[layeredfs.QualifiedPath][]T{}
	rest := make([]T, 0, len(items))
	for _, item := range items {
		place := key(path(item))
		if now, known := live[place]; known && deletes(item) && respells(path(item), now) {
			old[place] = append(old[place], item)
			continue
		}
		rest = append(rest, item)
	}
	if len(old) == 0 {
		return items
	}
	ordered := make([]T, 0, len(items))
	for _, item := range rest {
		place := key(path(item))
		if !deletes(item) {
			ordered = append(ordered, old[place]...)
			delete(old, place)
		}
		ordered = append(ordered, item)
	}
	return ordered
}

// EntriesInLandingOrder are the manifest's entries in the order that writes them well on a volume
// that takes two spellings for one name.
func (m Manifest) EntriesInLandingOrder() []ManifestEntry {
	return oldSpellingsFirst(m.Entries,
		func(entry ManifestEntry) layeredfs.QualifiedPath { return entry.Path },
		func(entry ManifestEntry) bool { return entry.Deleted || entry.Kind == layeredfs.EntryAbsent }, anySpelling)
}

// anySpelling is a path as the volume with the least exact names would compare it.
func anySpelling(path layeredfs.QualifiedPath) layeredfs.QualifiedPath {
	return layeredfs.QualifiedPath{RootID: path.RootID, Rel: layeredfs.NameFolding{Case: true, Unicode: true}.RelKey(path.Rel)}
}

// placeAll places changes in order.
func (p *targetPlan) placeAll(changes []PlannedChange) error {
	ordered := oldSpellingsFirst(changes,
		func(change PlannedChange) layeredfs.QualifiedPath { return change.Path },
		func(change PlannedChange) bool { return change.Action == ActionDelete }, p.key)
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
	if change.Path, err = p.locate(asked); err != nil {
		return err
	}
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
	place := p.key(change.Path)
	if i, known := p.at[place]; known {
		earlier := &p.placed[i]
		renamed := earlier.change.Action == ActionDelete && change.Action != ActionDelete && respells(earlier.asked, asked) && p.key(earlier.asked) == p.key(asked)
		switch {
		case renamed && earlier.change.Path == change.Path:
			// The project has the new spelling already.
			earlier.asked, earlier.change = asked, replacingTree(change)
			return nil
		case renamed:
		case sameOutcome(earlier.change, change):
			return nil
		default:
			p.shared = append(p.shared, SharedTarget{First: earlier.asked, Second: asked})
			return nil
		}
	}
	p.at[place] = len(p.placed)
	if removesTree(change.Action) {
		p.removed[place] = len(p.placed)
	}
	p.placed = append(p.placed, placedChange{asked: asked, change: change})
	return nil
}

// changes are the placed changes under their targets' names, each target once. A deletion in an
// inner root goes with the folder around that root.
func (p *targetPlan) changes() []PlannedChange {
	out := make([]PlannedChange, 0, len(p.placed))
	for _, placed := range p.placed {
		if placed.change.Action == ActionDelete && p.goesWithOuterRoot(placed.change.Path) {
			continue
		}
		out = append(out, placed.change)
	}
	return out
}

func (p *targetPlan) goesWithOuterRoot(path layeredfs.QualifiedPath) bool {
	for folder := range p.foldersAbove(path) {
		if _, removed := p.removed[p.key(folder)]; removed && folder.RootID != path.RootID {
			return true
		}
	}
	return false
}

// respellings are the targets that two changes name in two spellings.
func (p *targetPlan) respellings() []layeredfs.QualifiedPath {
	var out []layeredfs.QualifiedPath
	for _, placed := range p.placed {
		latest := p.placed[p.at[p.key(placed.change.Path)]].change.Path
		if latest != placed.change.Path {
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
		for folder := range p.foldersAbove(placed.change.Path) {
			i, removed := p.removed[p.key(folder)]
			if removed && !isBeneath(p.key(placed.asked), p.key(p.placed[i].asked)) {
				shared = append(shared, SharedTarget{First: p.placed[i].asked, Second: placed.asked, Inside: true})
			}
		}
	}
	return shared
}

// locate follows the links among a path's folders. What does not exist yet keeps its spelling.
func (p *targetPlan) locate(path layeredfs.QualifiedPath) (layeredfs.QualifiedPath, error) {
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
	return p.innermost(target), err
}

// innermost names a path by the innermost root around it. A root's own folder belongs to the root
// around that.
func (p *targetPlan) innermost(path layeredfs.QualifiedPath) layeredfs.QualifiedPath {
	if len(p.inner) == 0 {
		return path
	}
	parts := strings.Split(path.Rel, string(filepath.Separator))
	for i := 1; i < len(parts); i++ {
		if id, nested := p.inner[p.key(layeredfs.QualifiedPath{RootID: path.RootID, Rel: filepath.Join(parts[:i]...)})]; nested {
			return p.innermost(layeredfs.QualifiedPath{RootID: id, Rel: filepath.Join(parts[i:]...)})
		}
	}
	return path
}

// foldersAbove goes on from a root to the folders of the root around it.
func (p *targetPlan) foldersAbove(path layeredfs.QualifiedPath) func(yield func(layeredfs.QualifiedPath) bool) {
	return func(yield func(layeredfs.QualifiedPath) bool) {
		if id, known := p.rootIDs[path.RootID]; known {
			path.RootID = id
		}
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
		if _, removed := p.removed[p.key(folder)]; removed {
			return true
		}
	}
	return false
}

// spelled gives the last component of a path the spelling its place has once the placed changes
// are made. A free place takes the spelling asked for.
func (p *targetPlan) spelled(path layeredfs.QualifiedPath) (layeredfs.QualifiedPath, error) {
	if !p.foldings[path.RootID].Folds() {
		return path, nil
	}
	folder, name := filepath.Dir(path.Rel), filepath.Base(path.Rel)
	inner := p.innermost(path)
	if i, known := p.at[p.key(inner)]; known {
		if change := p.placed[i].change; change.Action != ActionDelete {
			path.Rel = filepath.Join(folder, filepath.Base(change.Path.Rel))
		}
		return path, nil
	}
	if p.removedAbove(inner) {
		return path, nil
	}
	names, err := p.namesIn(layeredfs.QualifiedPath{RootID: path.RootID, Rel: folder})
	if err != nil {
		return path, err
	}
	if present := names[p.foldings[path.RootID].RelKey(name)]; len(present) > 0 && !slices.Contains(present, name) {
		path.Rel = filepath.Join(folder, present[0])
	}
	return path, nil
}

// namesIn lists a folder of the project now, by the form that every spelling of a name shares.
func (p *targetPlan) namesIn(folder layeredfs.QualifiedPath) (map[string][]string, error) {
	place := p.key(folder)
	if names, known := p.listed[place]; known {
		return names, nil
	}
	root, err := p.tree.openTargetRoot(folder.RootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	present, err := root.names(folder.Rel)
	if err != nil {
		return nil, err
	}
	names := make(map[string][]string, len(present))
	for _, name := range present {
		shared := p.foldings[folder.RootID].RelKey(name)
		names[shared] = append(names[shared], name)
	}
	p.listed[place] = names
	return names, nil
}

// linkAt is where a link at path leads once the placed changes are made, or empty without one.
func (p *targetPlan) linkAt(path layeredfs.QualifiedPath) (string, error) {
	if i, known := p.at[p.key(path)]; known {
		switch change := p.placed[i].change; change.Action {
		case ActionSymlink:
			return change.LinkTarget, nil
		case ActionDelete, ActionMkdir, ActionReplaceWithDirectory, ActionReplaceDirWithRegular, ActionWriteRegular, ActionHardLink, ActionNoop:
			return "", nil
		}
	}
	if p.removedAbove(path) {
		return "", nil
	}
	return p.currentLink(path)
}

// currentLink is where a link at path leads now, or empty without one.
func (p *targetPlan) currentLink(path layeredfs.QualifiedPath) (string, error) {
	place := p.key(path)
	if link, known := p.links[place]; known {
		return link, nil
	}
	root, err := p.tree.openTargetRoot(path.RootID)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	link := ""
	info, err := root.Lstat(path.Rel)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
	case err != nil:
		return "", err
	case info.Mode()&fs.ModeSymlink != 0:
		if link, err = root.Readlink(path.Rel); err != nil {
			return "", err
		}
	}
	p.links[place] = link
	return link, nil
}

// replacesLinkAbove reports that a placed change puts something else where a link among path's
// folders is now, so nothing exists at path yet, whatever the link leads to.
func (p *targetPlan) replacesLinkAbove(path layeredfs.QualifiedPath) (bool, error) {
	for folder := range p.foldersAbove(path) {
		if i, known := p.at[p.key(folder)]; !known || p.placed[i].change.Action == ActionSymlink {
			continue
		}
		link, err := p.currentLink(folder)
		if err != nil || link != "" {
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
			pickMode(a.Mode, 0o644).Perm() == pickMode(b.Mode, 0o644).Perm() && a.contentSHA256() == b.contentSHA256() && maps.EqualFunc(a.Xattrs, b.Xattrs, bytes.Equal)
	case ActionMkdir, ActionReplaceWithDirectory:
		return (b.Action == ActionMkdir || b.Action == ActionReplaceWithDirectory) &&
			pickMode(a.Mode, 0o755).Perm() == pickMode(b.Mode, 0o755).Perm() && maps.EqualFunc(a.Xattrs, b.Xattrs, bytes.Equal)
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
