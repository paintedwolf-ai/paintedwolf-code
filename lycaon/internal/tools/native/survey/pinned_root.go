package survey

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

// pinnedRoot remembers which directory a view was admitted to, without holding
// it open between statements.
type pinnedRoot struct {
	path       string
	identity   fs.FileInfo
	beforeOpen func()
	beforeStep func(step int, part string)
}

func (p *pinnedRoot) pin(path string) error {
	root, err := os.OpenRoot(path)
	if err != nil {
		return graph.ErrRevoked
	}
	defer func() { _ = root.Close() }()
	info, err := root.Stat(".")
	if err != nil {
		return graph.ErrRevoked
	}
	p.path, p.identity = path, info
	return nil
}

func (p *pinnedRoot) forget() { p.path, p.identity = "", nil }

// open opens the root only while its path still names the pinned directory.
func (p *pinnedRoot) open() (*os.Root, error) {
	if p.beforeOpen != nil {
		p.beforeOpen()
	}
	if p.identity == nil {
		return nil, graph.ErrRevoked
	}
	root, err := openSameDirectory(os.OpenRoot, p.path, p.identity)
	if err != nil {
		return nil, graph.ErrRevoked
	}
	return root, nil
}

// absent proves that name still leads to no regular file. It holds each
// directory open while it looks at the next component, so replacing an
// ancestor cannot redirect the check, and it never follows a symbolic link.
func (p *pinnedRoot) absent(root *os.Root, name string) error {
	parts := strings.Split(name, "/")
	dir := root
	defer func() {
		if dir != root {
			_ = dir.Close()
		}
	}()
	for i, part := range parts {
		if p.beforeStep != nil {
			p.beforeStep(i, part)
		}
		info, err := dir.Lstat(part)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return graph.ErrRevoked
		}
		if i == len(parts)-1 {
			if info.Mode().IsRegular() {
				return graph.ErrRevoked
			}
			return nil
		}
		if !info.IsDir() {
			return nil
		}
		next, err := openSameDirectory(dir.OpenRoot, part, info)
		if err != nil {
			return graph.ErrRevoked
		}
		if dir != root {
			_ = dir.Close()
		}
		dir = next
	}
	return nil
}

var errDirectoryReplaced = errors.New("directory was replaced")

func openSameDirectory(open func(string) (*os.Root, error), name string, want fs.FileInfo) (*os.Root, error) {
	dir, err := open(name)
	if err != nil {
		return nil, err
	}
	got, err := dir.Stat(".")
	if err == nil && !os.SameFile(got, want) {
		err = errDirectoryReplaced
	}
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}
