package workspacebaseline

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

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
		qualifyRoot := func(id string) func(CaptureFile) error {
			return func(file CaptureFile) error {
				file.RootID = id
				file.Path = projectroot.BaselineDisplayPath(roots, id, file.ScopeRel)
				return visit(file)
			}
		}
		if len(roots) == 1 {
			return walkRoot(ctx, branch, false, qualifyRoot(roots[0].ID))
		}
		for _, root := range roots {
			dir, err := projectroot.BranchDirForID(root.ID)
			if err != nil {
				return err
			}
			if err := walkRoot(ctx, filepath.Join(branch, dir), false, qualifyRoot(root.ID)); err != nil {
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
			return walkRoot(ctx, branch, true, visit)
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
		return walkRoot(ctx, branch, true, func(file CaptureFile) error {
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

func walkRoot(ctx context.Context, root string, entire bool, visit func(CaptureFile) error) error {
	opened, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer func() { _ = opened.Close() }()
	walker := branchWalker{ctx: ctx, root: opened, abs: root, entire: entire, visit: visit}
	return walker.directory(".")
}

type branchWalker struct {
	ctx    context.Context
	root   *os.Root
	abs    string
	entire bool
	visit  func(CaptureFile) error
}

func (w branchWalker) directory(rel string) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	dir, err := w.root.Open(rel)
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
			if entry.IsDir() {
				if !w.entire && sandbox.ShouldSkipDir(path, entry.Name()) {
					continue
				}
				if err := w.directory(path); err != nil {
					return err
				}
				if !w.entire {
					continue
				}
			}
			abs := filepath.Join(w.abs, filepath.FromSlash(path))
			if !w.entire && sandbox.IsGitlinkDirEntry(entry.Name(), abs, entry) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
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
