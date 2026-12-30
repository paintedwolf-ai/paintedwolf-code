package fspath

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// DirectChild uses native separators. On Unix a backslash is part of a name.
func DirectChild(name string) bool {
	return name != "." && filepath.IsLocal(name) && filepath.Base(name) == name && strings.IndexByte(name, 0) < 0
}

// OpenDirectory checks a direct child's identity against the listing, or
// against its current name if the caller has not inspected it yet.
func OpenDirectory(parent *os.Root, name string, observed os.FileInfo) (*os.Root, error) {
	if !DirectChild(name) {
		return nil, os.ErrInvalid
	}
	child, err := parent.OpenRoot(DirectoryRootPath(name))
	if err != nil {
		if observed != nil && errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("directory disappeared: %s", name)
		}
		return nil, err
	}
	held, err := child.Stat(".")
	if err == nil && observed == nil {
		observed, err = parent.Lstat(name)
	}
	if err != nil || !observed.IsDir() || !os.SameFile(observed, held) {
		_ = child.Close()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, fmt.Errorf("directory changed: %s", name)
	}
	return child, nil
}

// ParentChain borrows Root and holds only the common ancestors of
// consecutive names. A returned directory lasts until the next lookup.
type ParentChain struct {
	Root       *os.Root
	chain      []*os.Root
	components []string
}

func (t *ParentChain) Close() {
	for i := 1; i < len(t.chain); i++ {
		_ = t.chain[i].Close()
	}
	t.chain = nil
	t.components = nil
}

// Parent returns nil without error for a missing parent or one replaced
// by a non-directory. A failed read or an identity change is an error.
func (t *ParentChain) Parent(rel string, create bool) (*os.Root, error) {
	if rel == "." || !filepath.IsLocal(rel) || filepath.Clean(rel) != rel {
		return nil, os.ErrInvalid
	}
	if len(t.chain) == 0 {
		if t.Root == nil {
			return nil, os.ErrInvalid
		}
		t.chain = append(t.chain, t.Root)
	}
	var parts []string
	if dir := filepath.Dir(rel); dir != "." {
		parts = strings.Split(dir, string(filepath.Separator))
	}
	shared := 0
	for shared < len(parts) && shared < len(t.components) && parts[shared] == t.components[shared] {
		shared++
	}
	for _, dir := range t.chain[shared+1:] {
		_ = dir.Close()
	}
	t.chain = t.chain[:shared+1]
	t.components = t.components[:shared]
	dir := t.chain[shared]
	for _, part := range parts[shared:] {
		info, err := dir.Lstat(part)
		if errors.Is(err, os.ErrNotExist) {
			if !create {
				return nil, nil
			}
			if err := dir.Mkdir(part, 0750); err != nil {
				return nil, err
			}
		} else if err != nil {
			return nil, err
		} else if !info.IsDir() {
			if create {
				return nil, os.ErrInvalid
			}
			return nil, nil
		}
		child, err := OpenDirectory(dir, part, info)
		if err != nil {
			return nil, err
		}
		t.chain = append(t.chain, child)
		t.components = append(t.components, part)
		dir = child
	}
	return dir, nil
}
