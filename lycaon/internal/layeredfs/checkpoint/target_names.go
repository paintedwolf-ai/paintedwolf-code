package checkpoint

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// ErrUnknownSpelling refuses a landing where it cannot be told whether two names are one file.
var ErrUnknownSpelling = errors.New("checkpoint: cannot tell whether two names are one file")

// targetNames answers whether two spellings name one place in the target roots. A folder answers for
// itself: what its volume says of how it compares names, and where the volume says nothing, what the
// project's own names show.
type targetNames struct {
	tree    *promotionTargets
	folders map[layeredfs.QualifiedPath]folderNames
	pairs   map[spellingPair]bool
	// unknown is the first question that nothing answers. It refuses the landing.
	unknown error
}

type spellingPair struct {
	folder layeredfs.QualifiedPath
	a, b   string
}

// folderNames are the names that a folder of the project lists, also by their loosest form.
type folderNames struct {
	listed  []string
	byLoose map[string][]string
}

func newTargetNames(tree *promotionTargets) *targetNames {
	return &targetNames{tree: tree, folders: map[layeredfs.QualifiedPath]folderNames{}, pairs: map[spellingPair]bool{}}
}

// loosely is a path as the volume with the least exact names would compare it. Two paths can be one
// place only if this is the same for both.
func loosely(path layeredfs.QualifiedPath) layeredfs.QualifiedPath {
	return layeredfs.QualifiedPath{RootID: path.RootID, Rel: loose(path.Rel)}
}

func loose(rel string) string {
	if strings.IndexFunc(rel, func(r rune) bool { return r >= 0x80 }) < 0 {
		return strings.ToLower(rel)
	}
	return layeredfs.NameFolding{Case: true, Unicode: true}.RelKey(rel)
}

// samePlace compares two paths of the target by the folders they go through.
func (n *targetNames) samePlace(a, b layeredfs.QualifiedPath) bool {
	if a == b {
		return true
	}
	if loosely(a) != loosely(b) {
		return false
	}
	namesA, namesB := strings.Split(a.Rel, string(filepath.Separator)), strings.Split(b.Rel, string(filepath.Separator))
	folder := layeredfs.QualifiedPath{RootID: a.RootID, Rel: "."}
	for i, name := range namesA {
		if name != namesB[i] && !n.oneName(folder, name, namesB[i]) {
			return false
		}
		folder.Rel = filepath.Join(folder.Rel, name)
	}
	return true
}

// oneName reports that folder takes two spellings for one name.
func (n *targetNames) oneName(folder layeredfs.QualifiedPath, a, b string) bool {
	pair := spellingPair{folder: folder, a: min(a, b), b: max(a, b)}
	one, asked := n.pairs[pair]
	if !asked {
		var err error
		if one, err = n.ask(folder, a, b); err != nil && n.unknown == nil {
			n.unknown = err
		}
		n.pairs[pair] = one
	}
	return one
}

func (n *targetNames) ask(folder layeredfs.QualifiedPath, a, b string) (bool, error) {
	root, err := n.tree.openTargetRoot(folder.RootID)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	// A folder that is still to be created compares names as the one around it does.
	standing := folder
	for standing.Rel != "." {
		if info, err := root.Stat(standing.Rel); err == nil && info.IsDir() {
			break
		}
		standing.Rel = filepath.Dir(standing.Rel)
	}
	folding, known := n.tree.nameFolding(filepath.Join(n.tree.roots[folder.RootID], standing.Rel))
	if folding.RelKey(a) == folding.RelKey(b) {
		return true, nil
	}
	if known {
		return false, nil
	}
	names, err := n.in(standing)
	if err != nil {
		return false, err
	}
	if standing == folder {
		hasA, hasB := slices.Contains(names.listed, a), slices.Contains(names.listed, b)
		switch {
		case hasA && hasB:
			return false, nil
		case hasA:
			return found(root, folder, b)
		case hasB:
			return found(root, folder, a)
		}
	}
	for _, kind := range differences(a, b) {
		if one, err := n.shown(root, standing, kind); err != nil || !one {
			if errors.Is(err, ErrUnknownSpelling) {
				err = fmt.Errorf("%w: %s and %s in %s", err, a, b, pathKey(folder))
			}
			return false, err
		}
	}
	return true, nil
}

// differences are the kinds of folding that it takes to make two spellings one name.
func differences(a, b string) []layeredfs.NameFolding {
	letters, forms := layeredfs.NameFolding{Case: true}, layeredfs.NameFolding{Unicode: true}
	switch {
	case letters.RelKey(a) == letters.RelKey(b):
		return []layeredfs.NameFolding{letters}
	case forms.RelKey(a) == forms.RelKey(b):
		return []layeredfs.NameFolding{forms}
	default:
		return []layeredfs.NameFolding{letters, forms}
	}
}

// shown reads from a name that is there, in the folder or in one around it, whether the volume also
// finds it by another spelling.
func (n *targetNames) shown(root *targetRoot, folder layeredfs.QualifiedPath, kind layeredfs.NameFolding) (bool, error) {
	for {
		names, err := n.in(folder)
		if err != nil {
			return false, err
		}
		for _, name := range names.listed {
			other, differs := kind.Respell(name)
			if !differs {
				continue
			}
			if slices.Contains(names.listed, other) {
				return false, nil
			}
			return found(root, folder, other)
		}
		if folder.Rel == "." {
			return false, ErrUnknownSpelling
		}
		folder.Rel = filepath.Dir(folder.Rel)
	}
}

func found(root *targetRoot, folder layeredfs.QualifiedPath, name string) (bool, error) {
	_, err := root.Lstat(filepath.Join(folder.Rel, name))
	if isAbsent(err) {
		return false, nil
	}
	return err == nil, err
}

// in lists a folder of the project as it is now.
func (n *targetNames) in(folder layeredfs.QualifiedPath) (folderNames, error) {
	if names, known := n.folders[folder]; known {
		return names, nil
	}
	root, err := n.tree.openTargetRoot(folder.RootID)
	if err != nil {
		return folderNames{}, err
	}
	defer func() { _ = root.Close() }()
	names := folderNames{byLoose: map[string][]string{}}
	if names.listed, err = root.names(folder.Rel); err != nil {
		return folderNames{}, err
	}
	for _, name := range names.listed {
		names.byLoose[loose(name)] = append(names.byLoose[loose(name)], name)
	}
	n.folders[folder] = names
	return names, nil
}

// present is the spelling by which the project lists path's own name, or the one asked for.
func (n *targetNames) present(path layeredfs.QualifiedPath) (layeredfs.QualifiedPath, error) {
	folder, name := layeredfs.QualifiedPath{RootID: path.RootID, Rel: filepath.Dir(path.Rel)}, filepath.Base(path.Rel)
	names, err := n.in(folder)
	if err != nil {
		return path, err
	}
	candidates := names.byLoose[loose(name)]
	if slices.Contains(candidates, name) {
		return path, nil
	}
	for _, candidate := range candidates {
		if n.oneName(folder, candidate, name) {
			path.Rel = filepath.Join(folder.Rel, candidate)
			return path, nil
		}
	}
	return path, nil
}

// refuseUnlisted refuses a name that the project finds but does not list: it is another spelling of
// a listed one, and nothing says of which. A folder that may not be listed says nothing of its names.
func (n *targetNames) refuseUnlisted(path layeredfs.QualifiedPath) error {
	names, err := n.in(layeredfs.QualifiedPath{RootID: path.RootID, Rel: filepath.Dir(path.Rel)})
	if err != nil || len(names.listed) == 0 || slices.Contains(names.listed, filepath.Base(path.Rel)) {
		return err
	}
	return fmt.Errorf("%w: %s is there, but its folder lists it by another name", ErrUnknownSpelling, pathKey(path))
}

// places holds one value for each place in the target, whatever spelling it is asked by.
type places[T any] map[layeredfs.QualifiedPath][]placeValue[T]

type placeValue[T any] struct {
	path  layeredfs.QualifiedPath
	value T
}

func (at places[T]) find(plan *targetPlan, path layeredfs.QualifiedPath) (value T, known bool) {
	if len(at) == 0 {
		return value, false
	}
	path = plan.rooted(path)
	for _, held := range at[loosely(path)] {
		if plan.names.samePlace(held.path, path) {
			return held.value, true
		}
	}
	return value, false
}

func (at places[T]) set(plan *targetPlan, path layeredfs.QualifiedPath, value T) {
	path = plan.rooted(path)
	bucket := at[loosely(path)]
	for i := range bucket {
		if plan.names.samePlace(bucket[i].path, path) {
			bucket[i].value = value
			return
		}
	}
	at[loosely(path)] = append(bucket, placeValue[T]{path, value})
}
