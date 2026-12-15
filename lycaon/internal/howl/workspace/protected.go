package workspace

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// LinkEntryLimit bounds metadata work across all paths in one captured
// invocation. Ordinary single-link files never consume this allowance.
const LinkEntryLimit = 65536

func (f *Frame) LinkChecks() int64 { return f.linkChecks.Load() }

func (f *Frame) checkEntry(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for {
		prior := f.LinkChecks()
		if prior >= LinkEntryLimit {
			return ErrUnavailable
		}
		if f.linkChecks.CompareAndSwap(prior, prior+1) {
			return nil
		}
	}
}

// ProtectsLink consults the private storage owner only on a multiply-linked
// regular entry observed through a held host root. Never open a SQLite file:
// even closing an unrelated descriptor can release POSIX record locks.
// Walk every session, including detached names, without following symlinks.
func (f *Frame) ProtectsLink(ctx context.Context, matches func(os.FileInfo) bool) (bool, error) {
	if f == nil || f.area == nil || f.area.directory == nil || matches == nil {
		return false, ErrUnavailable
	}
	if err := f.checkEntry(ctx); err != nil {
		return false, err
	}
	parent := filepath.Dir(f.area.directory.dir)
	if parent == filepath.Dir(parent) {
		return false, ErrUnavailable
	}
	info, err := os.Lstat(parent)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !info.IsDir() {
		return false, ErrUnavailable
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return false, ErrUnavailable
	}
	defer func() { _ = root.Close() }()
	held, err := root.Stat(".")
	if err != nil || !os.SameFile(info, held) {
		return false, ErrUnavailable
	}
	return f.linkedEntry(ctx, root, ".", matches, true)
}

func (f *Frame) linkedEntry(ctx context.Context, root *os.Root, dir string, matches func(os.FileInfo) bool, sessions bool) (bool, error) {
	entries, err := root.Open(dir)
	if err != nil {
		return false, ErrUnavailable
	}
	defer func() { _ = entries.Close() }()
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		page, err := entries.ReadDir(64)
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, ErrUnavailable
		}
		for _, e := range page {
			if err := f.checkEntry(ctx); err != nil {
				return false, err
			}
			name := filepath.Join(dir, e.Name())
			current, err := root.Lstat(name)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return false, ErrUnavailable
			}
			if current.Mode().IsRegular() && matches(current) {
				return true, nil
			}
			if sessions && current.IsDir() {
				found, err := f.linkedEntry(ctx, root, name, matches, false)
				if err != nil || found {
					return found, err
				}
			}
		}
	}
}
