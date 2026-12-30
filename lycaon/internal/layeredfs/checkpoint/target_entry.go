package checkpoint

import (
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

// The plan has resolved project links. Never resolve them again while
// acting on a canonical name, even if the replacement stays in the root.
type targetEntry struct {
	chain  fspath.ParentChain
	parent *targetRoot
	name   string
}

func (root *targetRoot) entry(rel string) (*targetEntry, error) {
	at := &targetEntry{chain: fspath.ParentChain{Root: root.root}, name: filepath.Base(rel)}
	dir, err := at.chain.Parent(rel, false)
	if err != nil {
		at.chain.Close()
		return nil, err
	}
	if dir != nil {
		at.parent = &targetRoot{root: dir, held: true, observe: root.observe}
	}
	return at, nil
}

func (at *targetEntry) close() { at.chain.Close() }

func (at *targetEntry) open() (*os.File, error) {
	if at.parent == nil {
		return nil, os.ErrNotExist
	}
	at.parent.observe.saw("open")
	return fseffect.OpenReadChild(at.parent.root, at.name)
}

func (root *targetRoot) openEntry(rel string) (*os.File, error) {
	at, err := root.entry(rel)
	if err != nil {
		return nil, err
	}
	defer at.close()
	return at.open()
}
