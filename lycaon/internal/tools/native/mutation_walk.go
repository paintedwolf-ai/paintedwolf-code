package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// Each active directory retains at most one page; empty directories do not
// accumulate in a plan. Descriptor-relative reads keep traversal in its root.
// Leave names the entries the walk passes over; nil passes over none.
// Unread says whether a folder that cannot be opened is passed over; nil fails the walk.
func walkMutationTree(ctx context.Context, root *fseffect.ReadRoot, base, rel string, opened func(*os.File) error, leave func(rel string, link bool) bool, unread func(rel string) bool, visit, after func(string, os.FileInfo) error, memory *toolcontract.ProgramMemory) error {
	// Retain the current page, its replacement page, entry metadata and recursive
	// frame before ReadDir allocates. The enclosing program bounds total depth.
	release, err := memory.ReserveProgramState(ctx, 2*128*int64(2048+len(base)+len(rel)))
	if err != nil {
		return err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := projectpaths.OpenFolder(root, filepath.Join(base, rel))
	if errors.Is(err, os.ErrPermission) && unread != nil && unread(rel) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("read %s: directory changed", rel)
	}
	if opened != nil {
		if err := opened(dir); err != nil {
			return err
		}
	}
	if err := visit(rel, info); err != nil {
		return err
	}
	for {
		entries, readErr := dir.ReadDir(128)
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			child := filepath.Join(rel, entry.Name())
			if leave != nil && leave(child, info.Mode()&os.ModeSymlink != 0) {
				continue
			}
			if info.IsDir() {
				if err := walkMutationTree(ctx, root, base, child, nil, leave, unread, visit, after, memory); err != nil {
					return err
				}
			} else if err := visit(child, info); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	if after != nil {
		return after(rel, info)
	}
	return nil
}
