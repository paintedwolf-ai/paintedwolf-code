package checkpoint

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// targetView is what a preview reads a project through.
type targetView interface {
	observeTarget(layeredfs.QualifiedPath) (TargetObservation, error)
	readObservedTarget(TargetObservation) ([]byte, error)
	childNames(layeredfs.QualifiedPath) ([]string, error)
}

// UnreadableTargetError names a project path that a composition had to read and could not.
type UnreadableTargetError struct {
	Path layeredfs.QualifiedPath
	Err  error
}

func (e *UnreadableTargetError) Error() string {
	return fmt.Sprintf("checkpoint: read %s: %v", pathKey(e.Path), e.Err)
}

func (e *UnreadableTargetError) Unwrap() error { return e.Err }

// maxLinksFollowed bounds the symlinks one path may pass through.
const maxLinksFollowed = 32

// plannedTree is the target roots with planned changes over them. It gives the
// answers the roots would give once those changes were applied, and writes nothing.
type plannedTree struct {
	disk     *promotionTargets
	places   map[string]string
	foldings map[string]layeredfs.NameFolding
	nodes    map[string]*plannedNode
	children map[string]map[string]struct{}
	observed map[string]TargetObservation
	kinds    map[string]placeKind
}

// placeKind is what the roots hold at a place, and where a symlink leads.
type placeKind struct {
	kind layeredfs.EntryKind
	link string
}

// plannedNode is what a planned change leaves at one place. An absent node is a removal.
type plannedNode struct {
	path  layeredfs.QualifiedPath
	state TargetObservation
	// body holds merged content. A result's own content is read through from.
	body   []byte
	from   Contents
	xattrs map[string][]byte
	// emptied means nothing the roots hold below this directory shows through it.
	emptied bool
}

func newPlannedTree(disk *promotionTargets) *plannedTree {
	return &plannedTree{
		disk: disk, places: map[string]string{}, foldings: map[string]layeredfs.NameFolding{},
		nodes: map[string]*plannedNode{}, children: map[string]map[string]struct{}{}, observed: map[string]TargetObservation{},
		kinds: map[string]placeKind{},
	}
}

func (t *plannedTree) fork() *plannedTree {
	fork := *t
	fork.nodes = maps.Clone(t.nodes)
	fork.children = make(map[string]map[string]struct{}, len(t.children))
	for parent, children := range t.children {
		fork.children[parent] = maps.Clone(children)
	}
	return &fork
}

// key names a place whichever root reaches it and however its name is spelled.
func (t *plannedTree) key(path layeredfs.QualifiedPath) (string, error) {
	place, known := t.places[path.RootID]
	if !known {
		dir, ok := t.disk.roots[path.RootID]
		if !ok {
			return "", layeredfs.ErrInvalidRoot
		}
		var err error
		if place, err = filepath.EvalSymlinks(dir); err != nil {
			return "", err
		}
		if place, err = filepath.Abs(place); err != nil {
			return "", err
		}
		t.places[path.RootID], t.foldings[path.RootID] = place, layeredfs.ProbeNameFolding(place)
	}
	full := strings.TrimPrefix(filepath.ToSlash(filepath.Join(place, path.Rel)), "/")
	return "/" + t.foldings[path.RootID].RelKey(full), nil
}

// lookup returns the planned node at a resolved place. hidden means that a
// planned change above it leaves nothing there.
func (t *plannedTree) lookup(at layeredfs.QualifiedPath) (node *plannedNode, hidden bool, err error) {
	key, err := t.key(at)
	if err != nil {
		return nil, false, err
	}
	if node := t.nodes[key]; node != nil {
		return node, false, nil
	}
	for parent := path.Dir(key); parent != path.Dir(parent); parent = path.Dir(parent) {
		if above := t.nodes[parent]; above != nil {
			return nil, above.emptied || above.state.Kind != layeredfs.EntryDirectory, nil
		}
	}
	return nil, false, nil
}

// stat returns the kind and, for a symlink, the destination of a resolved place.
func (t *plannedTree) stat(path layeredfs.QualifiedPath) (layeredfs.EntryKind, string, error) {
	node, hidden, err := t.lookup(path)
	if err != nil {
		return "", "", err
	}
	if node != nil {
		return node.state.Kind, node.state.LinkTarget, nil
	}
	if hidden {
		return layeredfs.EntryAbsent, "", nil
	}
	key, err := t.key(path)
	if err != nil {
		return "", "", err
	}
	place, known := t.kinds[key]
	if !known {
		if place, err = t.disk.placeKind(path); err != nil {
			return "", "", err
		}
		t.kinds[key] = place
	}
	return place.kind, place.link, nil
}

func (tree *promotionTargets) placeKind(path layeredfs.QualifiedPath) (placeKind, error) {
	root, err := tree.openTargetRoot(path.RootID)
	if err != nil {
		return placeKind{}, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(path.Rel)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return placeKind{kind: layeredfs.EntryAbsent}, nil
	case err != nil:
		return placeKind{}, err
	case info.Mode()&fs.ModeSymlink != 0:
		link, err := root.Readlink(path.Rel)
		return placeKind{layeredfs.EntrySymlink, link}, err
	case info.IsDir():
		return placeKind{kind: layeredfs.EntryDirectory}, nil
	default:
		return placeKind{kind: layeredfs.EntryRegular}, nil
	}
}

// resolve follows the symlinks in a path's parents, as opening it below its root
// does. It reports false when a parent is not a directory. With create, missing
// parents become planned directories.
func (t *plannedTree) resolve(path layeredfs.QualifiedPath, create bool) (layeredfs.QualifiedPath, bool, error) {
	split := func(rel string) []string { return strings.Split(filepath.ToSlash(rel), "/") }
	at := layeredfs.QualifiedPath{RootID: path.RootID, Rel: "."}
	parents := split(filepath.Dir(filepath.Clean(path.Rel)))
	links, fromLink := 0, 0
	for len(parents) > 0 {
		name := parents[0]
		parents = parents[1:]
		inLink := fromLink > 0
		fromLink = max(0, fromLink-1)
		switch name {
		case "", ".":
			continue
		case "..":
			if at.Rel == "." {
				return at, false, fmt.Errorf("checkpoint: %s leaves its root through a symlink", pathKey(path))
			}
			at.Rel = filepath.Dir(at.Rel)
			continue
		}
		next := layeredfs.QualifiedPath{RootID: at.RootID, Rel: filepath.Join(at.Rel, name)}
		kind, link, err := t.stat(next)
		if err != nil {
			return at, false, err
		}
		switch kind {
		case layeredfs.EntryDirectory:
			at = next
		case layeredfs.EntrySymlink:
			if links++; links > maxLinksFollowed || filepath.IsAbs(link) {
				return at, false, fmt.Errorf("checkpoint: %s passes through a symlink that cannot be followed", pathKey(path))
			}
			into := split(link)
			parents, fromLink = append(into, parents...), fromLink+len(into)
		case layeredfs.EntryAbsent:
			if !create {
				return at, false, nil
			}
			if inLink {
				return at, false, ErrStalePreviewTargetChanged
			}
			if err := t.put(next, plannedNode{state: TargetObservation{Kind: layeredfs.EntryDirectory, Mode: fs.ModeDir | 0o755}, emptied: true}); err != nil {
				return at, false, err
			}
			at = next
		default:
			if create {
				return at, false, ErrStalePreviewTargetChanged
			}
			return at, false, nil
		}
	}
	at.Rel = filepath.Join(at.Rel, filepath.Base(path.Rel))
	return at, true, nil
}

func (t *plannedTree) put(at layeredfs.QualifiedPath, node plannedNode) error {
	key, err := t.key(at)
	if err != nil {
		return err
	}
	node.path = at
	t.nodes[key] = &node
	parent := path.Dir(key)
	if t.children[parent] == nil {
		t.children[parent] = map[string]struct{}{}
	}
	t.children[parent][key] = struct{}{}
	return nil
}

// remove plans the removal of a place and of everything below it.
func (t *plannedTree) remove(path layeredfs.QualifiedPath) error {
	key, err := t.key(path)
	if err != nil {
		return err
	}
	t.forgetBelow(key)
	return t.put(path, plannedNode{state: TargetObservation{Kind: layeredfs.EntryAbsent}})
}

func (t *plannedTree) forgetBelow(key string) {
	for child := range t.children[key] {
		t.forgetBelow(child)
		delete(t.nodes, child)
	}
	delete(t.children, key)
}

func (t *plannedTree) observeTarget(path layeredfs.QualifiedPath) (TargetObservation, error) {
	absent := TargetObservation{Path: path, Kind: layeredfs.EntryAbsent}
	at, reached, err := t.resolve(path, false)
	if err != nil || !reached {
		return absent, err
	}
	node, hidden, err := t.lookup(at)
	if err != nil || hidden {
		return absent, err
	}
	var state TargetObservation
	if node != nil {
		state = node.state
	} else if state, err = t.onDisk(at); err != nil {
		return TargetObservation{}, err
	}
	state.Path = path
	if state.Kind != layeredfs.EntryDirectory {
		return state, nil
	}
	key, err := t.key(at)
	if err != nil {
		return TargetObservation{}, err
	}
	if node == nil && len(t.children[key]) == 0 {
		return state, nil
	}
	entries, err := t.entries(at)
	if err != nil {
		return TargetObservation{}, err
	}
	state.DirEmpty = len(entries) == 0
	state.DirectorySHA256, err = directoryDigest(entries)
	return state, err
}

// onDisk observes a resolved place in the roots, once.
func (t *plannedTree) onDisk(at layeredfs.QualifiedPath) (TargetObservation, error) {
	key, err := t.key(at)
	if err != nil {
		return TargetObservation{}, err
	}
	if state, ok := t.observed[key]; ok {
		return state, nil
	}
	state, err := t.disk.observeTarget(at)
	if err != nil {
		return TargetObservation{}, &UnreadableTargetError{Path: at, Err: err}
	}
	t.observed[key] = state
	return state, nil
}

func (t *plannedTree) readObservedTarget(observed TargetObservation) ([]byte, error) {
	at, reached, err := t.resolve(observed.Path, false)
	if err != nil {
		return nil, err
	}
	if !reached {
		return nil, ErrStalePreviewTargetChanged
	}
	node, hidden, err := t.lookup(at)
	if err != nil {
		return nil, err
	}
	if hidden {
		return nil, ErrStalePreviewTargetChanged
	}
	if node == nil {
		observed.Path = at
		body, err := t.disk.readObservedTarget(observed)
		if err != nil {
			return nil, &UnreadableTargetError{Path: at, Err: err}
		}
		return body, nil
	}
	if node.state.SHA256 != observed.SHA256 {
		return nil, ErrStalePreviewTargetChanged
	}
	return t.content(node)
}

func (t *plannedTree) content(node *plannedNode) ([]byte, error) {
	if node.from != nil {
		return node.from.ReadBlob(node.state.SHA256)
	}
	return node.body, nil
}

func (t *plannedTree) childNames(path layeredfs.QualifiedPath) ([]string, error) {
	at, reached, err := t.resolve(path, false)
	if err != nil {
		return nil, err
	}
	if !reached {
		return nil, fs.ErrNotExist
	}
	entries, err := t.entries(at)
	return slices.Sorted(maps.Keys(entries)), err
}

// entries lists a resolved directory by name with the type of each entry.
func (t *plannedTree) entries(at layeredfs.QualifiedPath) (map[string]fs.FileMode, error) {
	node, hidden, err := t.lookup(at)
	if err != nil {
		return nil, err
	}
	out := map[string]fs.FileMode{}
	if !hidden && (node == nil || !node.emptied) {
		if out, err = t.disk.directoryEntries(at); err != nil {
			return nil, err
		}
	}
	key, err := t.key(at)
	if err != nil {
		return nil, err
	}
	folding := t.foldings[at.RootID]
	for child := range t.children[key] {
		node := t.nodes[child]
		name := filepath.Base(node.path.Rel)
		maps.DeleteFunc(out, func(held string, _ fs.FileMode) bool { return folding.RelKey(held) == folding.RelKey(name) })
		if node.state.Kind != layeredfs.EntryAbsent {
			out[name] = node.state.Mode.Type()
		}
	}
	return out, nil
}

// apply plans one change with the effect that writing it to the roots would have.
// The content of a file is read through from later, or kept when from is nil.
func (t *plannedTree) apply(change PlannedChange, from Contents) error {
	if change.Action == ActionNoop {
		return nil
	}
	at, reached, err := t.resolve(change.Path, change.Action != ActionDelete)
	if err != nil {
		return err
	}
	if change.Action == ActionDelete {
		if !reached {
			return nil
		}
		return t.remove(at)
	}
	node := plannedNode{xattrs: change.Xattrs}
	switch change.Action {
	case ActionMkdir:
		kind, _, err := t.stat(at)
		if err != nil {
			return err
		}
		if kind != layeredfs.EntryAbsent && kind != layeredfs.EntryDirectory {
			return ErrStalePreviewTargetChanged
		}
		held, _, err := t.lookup(at)
		if err != nil {
			return err
		}
		node.state = TargetObservation{Kind: layeredfs.EntryDirectory, Mode: fs.ModeDir | pickMode(change.Mode, 0o755).Perm()}
		node.emptied = kind == layeredfs.EntryAbsent || held != nil && held.emptied
		return t.put(at, node)
	case ActionReplaceWithDirectory:
		node.state = TargetObservation{Kind: layeredfs.EntryDirectory, Mode: fs.ModeDir | pickMode(change.Mode, 0o755).Perm()}
		node.emptied = true
	case ActionWriteRegular, ActionReplaceDirWithRegular:
		node.state = TargetObservation{
			Kind: layeredfs.EntryRegular, Mode: pickMode(change.Mode, 0o644).Perm(),
			SHA256: change.MergedSHA256, Size: int64(len(change.MergedBytes)),
		}
		if node.from = from; from == nil {
			node.body = change.MergedBytes
		}
	case ActionSymlink:
		node.state = TargetObservation{Kind: layeredfs.EntrySymlink, Mode: fs.ModeSymlink | 0o777, LinkTarget: change.LinkTarget}
	case ActionHardLink:
		source, err := t.linkSource(change)
		if err != nil {
			return err
		}
		node.state, node.body, node.from, node.xattrs = source.state, source.body, source.from, source.xattrs
	default:
		return fmt.Errorf("checkpoint: unsupported action %q", change.Action)
	}
	if err := t.remove(at); err != nil {
		return err
	}
	return t.put(at, node)
}

func (t *plannedTree) linkSource(change PlannedChange) (*plannedNode, error) {
	if change.HardLinkSource == nil || change.HardLinkSource.RootID != change.Path.RootID {
		return nil, syscall.EXDEV
	}
	at, reached, err := t.resolve(*change.HardLinkSource, false)
	if err != nil {
		return nil, err
	}
	if !reached {
		return nil, fs.ErrNotExist
	}
	node, _, err := t.lookup(at)
	if err == nil && (node == nil || node.state.Kind != layeredfs.EntryRegular) {
		err = ErrStalePreviewTargetChanged
	}
	return node, err
}
