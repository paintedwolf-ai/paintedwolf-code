package checkpoint

import (
	"errors"
	"io/fs"
	"os"
	"syscall"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

// A promotion's target root is often on a remote volume, where every operation is a round trip. A
// transaction holds one validated root per root ID for its whole run instead of opening and checking
// the root again for every path.

// targetRoot is an open target root. A held root stays open for the transaction, so closing it here
// does nothing.
type targetRoot struct {
	root    *os.Root
	held    bool
	observe operationObserver
}

// operationObserver is told the kind of each operation on a target root. The zero value tells nobody.
type operationObserver func(kind string)

func (o operationObserver) saw(kind string) {
	if o != nil {
		o(kind)
	}
}

func (r *targetRoot) Close() error {
	if r.held {
		return nil
	}
	return r.root.Close()
}

func (r *targetRoot) Name() string { return r.root.Name() }

func (r *targetRoot) FS() fs.FS { return r.root.FS() }

func (r *targetRoot) Lstat(name string) (fs.FileInfo, error) {
	r.observe.saw("lstat")
	return r.root.Lstat(name)
}

func (r *targetRoot) Stat(name string) (fs.FileInfo, error) {
	r.observe.saw("stat")
	return r.root.Stat(name)
}

func (r *targetRoot) Open(name string) (*os.File, error) {
	r.observe.saw("open")
	return r.root.Open(name)
}

func (r *targetRoot) OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	r.observe.saw("open")
	return r.root.OpenFile(name, flag, perm)
}

// names lists a folder. One that is absent or may not be listed has no names to tell.
func (r *targetRoot) names(folder string) ([]string, error) {
	dir, err := r.Open(folder)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ENOTDIR) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	names, err := dir.Readdirnames(-1)
	if errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	return names, err
}

func (r *targetRoot) ReadFile(name string) ([]byte, error) {
	r.observe.saw("open")
	return r.root.ReadFile(name)
}

func (r *targetRoot) Readlink(name string) (string, error) {
	r.observe.saw("readlink")
	return r.root.Readlink(name)
}

func (r *targetRoot) Mkdir(name string, perm fs.FileMode) error {
	r.observe.saw("mkdir")
	return r.root.Mkdir(name, perm)
}

func (r *targetRoot) Remove(name string) error {
	r.observe.saw("remove")
	return r.root.Remove(name)
}

// removeEmptyFolder takes a folder away only once nothing is left in it.
func (r *targetRoot) removeEmptyFolder(name string) error {
	r.observe.saw("remove")
	err := fseffect.RemoveRootEntry(r.root, name, true)
	switch {
	case errors.Is(err, fseffect.ErrRootNotExist):
		return nil
	case errors.Is(err, fseffect.ErrRootNotEmpty), errors.Is(err, fseffect.ErrRootNotDir):
		return errors.Join(ErrStalePreviewTargetChanged, err)
	}
	return err
}

// openFolder opens a direct child without following a link. The caller closes its root.
func (r *targetRoot) openFolder(name string) (*targetRoot, error) {
	r.observe.saw("open")
	folder, err := fspath.OpenDirectory(r.root, name, nil)
	if errors.Is(err, syscall.ENOTDIR) {
		err = errors.Join(ErrStalePreviewTargetChanged, err)
	}
	if err != nil {
		return nil, err
	}
	return &targetRoot{root: folder, held: true, observe: r.observe}, nil
}

// publish puts a staged entry at name, which was last seen to hold was. A newer entry stays.
func (r *targetRoot) publish(staged, name string, was fseffect.Occupant) error {
	r.observe.saw("rename")
	return staleTarget(fseffect.ReplaceChild(r.root, staged, name, was))
}

// withdraw removes name, which was last seen to hold was, by way of aside. A newer entry stays.
func (r *targetRoot) withdraw(aside, name string, was fseffect.Occupant) error {
	r.observe.saw("remove")
	return staleTarget(fseffect.RemoveChild(r.root, aside, name, was))
}

func staleTarget(err error) error {
	if errors.Is(err, fseffect.ErrPredicateChanged) {
		return errors.Join(ErrStalePreviewTargetChanged, err)
	}
	return err
}

func (r *targetRoot) Symlink(oldname, newname string) error {
	r.observe.saw("symlink")
	return r.root.Symlink(oldname, newname)
}
