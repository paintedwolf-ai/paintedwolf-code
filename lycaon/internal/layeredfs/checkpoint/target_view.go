package checkpoint

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"syscall"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// targetView is the project that a landing is worked out on. Everything a preview asks about the
// project goes through it.
type targetView interface {
	observeTarget(path layeredfs.QualifiedPath) (TargetObservation, error)
	readObservedTarget(observed TargetObservation) ([]byte, error)
	placeKind(path layeredfs.QualifiedPath) (placeKind, error)
	childNames(folder layeredfs.QualifiedPath) ([]string, error)
	nameFolding(folder layeredfs.QualifiedPath) (folderFolding, error)
}

// placeKind is what is at a place, and where a link leads.
type placeKind struct {
	kind layeredfs.EntryKind
	link string
}

// folderFolding is how a folder compares names. A folder that is still to be created compares them as
// standing does, the nearest one around it. known is false when the volume does not tell.
type folderFolding struct {
	standing layeredfs.QualifiedPath
	folding  layeredfs.NameFolding
	known    bool
}

func (tree *promotionTargets) placeKind(path layeredfs.QualifiedPath) (placeKind, error) {
	root, err := tree.openTargetRoot(path.RootID)
	if err != nil {
		return placeKind{}, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(path.Rel)
	switch {
	case isAbsent(err):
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

func (tree *promotionTargets) childNames(folder layeredfs.QualifiedPath) ([]string, error) {
	root, err := tree.openTargetRoot(folder.RootID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errTargetRoot, err)
	}
	defer func() { _ = root.Close() }()
	return root.childNames(folder.Rel)
}

func (tree *promotionTargets) nameFolding(folder layeredfs.QualifiedPath) (folderFolding, error) {
	root, err := tree.openTargetRoot(folder.RootID)
	if err != nil {
		return folderFolding{}, err
	}
	defer func() { _ = root.Close() }()
	out := folderFolding{standing: folder}
	for ; out.standing.Rel != "."; out.standing.Rel = filepath.Dir(out.standing.Rel) {
		if info, err := root.Stat(out.standing.Rel); err == nil && info.IsDir() {
			break
		}
	}
	probe := layeredfs.KnownNameFolding
	if tree.folding != nil {
		probe = tree.folding
	}
	out.folding, out.known = probe(filepath.Join(tree.roots[folder.RootID], out.standing.Rel))
	return out, nil
}

var errTargetRoot = errors.New("checkpoint: open target root")

// tellable has no names for a folder that is absent or may not be listed. A root that cannot be
// opened stays an error.
func tellable(names []string, err error) ([]string, error) {
	if errors.Is(err, errTargetRoot) {
		return nil, err
	}
	if isAbsent(err) || errors.Is(err, fs.ErrPermission) {
		return nil, nil
	}
	return names, err
}

// isAbsent reports that nothing is at the path that err is about.
func isAbsent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}
