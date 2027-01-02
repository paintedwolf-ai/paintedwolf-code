package workspacebaseline

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// Branch walks the prepared workspace with the worker's file inclusion policy.
// Git ignore rules and scanner admission do not participate.
func Branch(roots []projectroot.RootRef, branch string) Walk {
	return func(ctx context.Context, visit func(CaptureFile) error) error {
		if err := validateRoots(roots); err != nil {
			return err
		}
		qualifyRoot := func(root projectroot.RootRef) func(CaptureFile) error {
			return func(file CaptureFile) error {
				file.RootID = root.ID
				file.RootPath = root.Path
				file.Path = projectroot.BaselineDisplayPath(roots, root.ID, file.ScopeRel)
				return visit(file)
			}
		}
		if len(roots) == 1 {
			return walkRoot(ctx, branch, "", false, qualifyRoot(roots[0]))
		}
		for _, root := range roots {
			dir, err := projectroot.BranchDirForID(root.ID)
			if err != nil {
				return err
			}
			if err := walkRoot(ctx, branch, dir, false, qualifyRoot(root)); err != nil {
				return err
			}
		}
		return nil
	}
}

// EntireBranch includes files outside the prepared roots (empty RootID)
// and inside directories excluded from ordinary change listings.
func EntireBranch(roots []projectroot.RootRef, branch string) Walk {
	return func(ctx context.Context, visit func(CaptureFile) error) error {
		if len(roots) == 0 {
			return walkRoot(ctx, branch, "", true, visit)
		}
		if err := validateRoots(roots); err != nil {
			return err
		}
		mapped := make(map[string]string, len(roots))
		for _, root := range roots {
			dir, err := projectroot.BranchDirForID(root.ID)
			if err != nil {
				return err
			}
			mapped[dir] = root.ID
		}
		return walkRoot(ctx, branch, "", true, func(file CaptureFile) error {
			if len(roots) == 1 {
				file.RootID = roots[0].ID
			} else if file.Info.IsDir() && mapped[file.Path] != "" {
				file.RootID, file.ScopeRel = mapped[file.Path], "."
			} else if dir, rel, ok := strings.Cut(file.Path, "/"); ok && mapped[dir] != "" {
				file.RootID, file.ScopeRel = mapped[dir], rel
			}
			return visit(file)
		})
	}
}

func walkRoot(ctx context.Context, root, mapped string, entire bool, visit func(CaptureFile) error) error {
	opened, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer func(parent *os.Root) { _ = parent.Close() }(opened)
	if mapped != "" {
		child, err := fspath.OpenDirectory(opened, mapped, nil)
		if err != nil {
			return err
		}
		defer func() { _ = child.Close() }()
		opened = child
		root = filepath.Join(root, mapped)
	}
	walker := branchWalker{ctx: ctx, abs: root, entire: entire, visit: visit}
	return walker.directory(opened, ".")
}

type branchWalker struct {
	ctx context.Context

	abs    string
	entire bool
	visit  func(CaptureFile) error
}

func (w branchWalker) directory(parent *os.Root, rel string) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	dir, err := parent.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	for {
		entries, readErr := dir.ReadDir(128)
		for _, entry := range entries {
			if err := w.ctx.Err(); err != nil {
				return err
			}
			path := filepath.ToSlash(filepath.Join(rel, entry.Name()))
			if !w.entire && sandbox.OmitWorkerPath(path) {
				continue
			}
			info, err := parent.Lstat(entry.Name())
			if err != nil {
				return err
			}
			if info.IsDir() {
				child, err := fspath.OpenDirectory(parent, entry.Name(), info)
				if err != nil {
					return err
				}
				err = w.directory(child, path)
				_ = child.Close()
				if err != nil {
					return err
				}
				if !w.entire {
					continue
				}
			}
			abs := filepath.Join(w.abs, filepath.FromSlash(path))

			if err := w.visit(CaptureFile{ScopeRel: path, Path: path, Abs: abs, Info: info}); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}
