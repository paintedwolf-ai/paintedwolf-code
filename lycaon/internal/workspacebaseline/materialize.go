package workspacebaseline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/lycaon/lycaon/internal/fileclone"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
)

// MaterializeReport describes one rebuilt branch tree.
type MaterializeReport struct {
	Files   int
	Bytes   int64
	Deleted int
	// Unavailable lists opaque baseline paths with no stand-in on disk; the
	// rebuilt tree lacks them.
	Unavailable []string
	// Substituted lists opaque baseline paths where the project's current copy
	// stood in for the unpinned baseline body.
	Substituted []string
}

// Materialize rebuilds a branch tree from its baseline and overlay manifests,
// restoring modes and modification times so the baseline comparison reports
// exactly the overlay's changes. Opaque baseline bodies are not pinned; current
// names the file that stands in for one, or "" when nothing can.
func Materialize(ctx context.Context, baselinePath, overlayPath string, blobs *sourceblob.Store, roots []projectroot.RootRef, branch string, current func(path string) string) (MaterializeReport, error) {
	if err := validateRoots(roots); err != nil {
		return MaterializeReport{}, err
	}
	baseline, err := Open(ctx, baselinePath, blobs)
	if err != nil {
		return MaterializeReport{}, err
	}
	defer func() { _ = baseline.Close() }()
	var overlay *Reader
	if overlayPath != "" {
		overlay, err = Open(ctx, overlayPath, blobs)
		if err != nil {
			return MaterializeReport{}, err
		}
		defer func() { _ = overlay.Close() }()
	}
	entries, deleted, err := rebuildPlan(ctx, baseline, overlay, roots)
	if err != nil {
		return MaterializeReport{}, err
	}
	if err := os.Mkdir(branch, 0750); err != nil && !errors.Is(err, os.ErrExist) {
		return MaterializeReport{}, err
	}
	root, err := os.OpenRoot(branch)
	if err != nil {
		return MaterializeReport{}, err
	}
	tree := branchTree{branch: branch, parents: fspath.ParentChain{Root: root}}
	defer tree.close()
	if err := checkSkeleton(root, roots); err != nil {
		return MaterializeReport{}, err
	}
	report := MaterializeReport{Deleted: deleted}
	var folders []restoreEntry
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return MaterializeReport{}, err
		}
		parent, err := tree.parents.Parent(e.rel, true)
		if err != nil {
			return MaterializeReport{}, err
		}
		name := filepath.Base(e.rel)
		f := e.File
		switch {
		case os.FileMode(f.Mode).IsDir():
			if err := parent.Mkdir(name, 0700); err != nil {
				return MaterializeReport{}, err
			}
			folders = append(folders, e)
		case f.LinkTarget != "":
			if err := parent.Symlink(f.LinkTarget, name); err != nil {
				return MaterializeReport{}, err
			}
			if err := lchtimes(parent, name, time.Unix(0, f.MtimeNano)); err != nil {
				return MaterializeReport{}, err
			}
			report.Files++
		default:
			if !f.HasContent() {
				src := ""
				if current != nil {
					src = current(projectroot.BaselineDisplayPath(roots, e.RootID, e.ScopeRel))
				}
				if src == "" {
					report.Unavailable = append(report.Unavailable, e.Path)
					continue
				}
				if err := standIn(parent, name, src); err != nil {
					return MaterializeReport{}, fmt.Errorf("restore %s: %w", e.Path, err)
				}
				report.Substituted = append(report.Substituted, e.Path)
			} else {
				out, err := parent.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if err != nil {
					return MaterializeReport{}, err
				}
				if err := errors.Join(baseline.blobs.CopySHA(ctx, f.SHA256, out), out.Close()); err != nil {
					return MaterializeReport{}, fmt.Errorf("restore %s: %w", e.Path, err)
				}
			}
			if err := finishEntry(parent, name, f); err != nil {
				return MaterializeReport{}, err
			}
			report.Files++
			report.Bytes += f.Size
		}
	}
	for i := len(folders) - 1; i >= 0; i-- {
		e := folders[i]
		parent, err := tree.parents.Parent(e.rel, false)
		if err != nil {
			return MaterializeReport{}, err
		}
		if parent == nil {
			return MaterializeReport{}, os.ErrNotExist
		}
		if err := finishEntry(parent, filepath.Base(e.rel), e.File); err != nil {
			return MaterializeReport{}, err
		}
	}
	return report, nil
}

// RebuildWorkerWorkspace creates only the mapped root folders. Nothing
// already in a destination may be replaced in the course of rebuilding.
func checkSkeleton(root *os.Root, roots []projectroot.RootRef) error {
	allowed := map[string]bool{}
	if len(roots) > 1 {
		for _, r := range roots {
			name, err := projectroot.BranchDirForID(r.ID)
			if err != nil {
				return err
			}
			allowed[name] = true
		}
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !allowed[e.Name()] || !e.IsDir() {
			return fmt.Errorf("rebuild destination is not empty: %q", e.Name())
		}
		child, err := fspath.OpenDirectory(root, e.Name(), nil)
		if err != nil {
			return err
		}
		err = checkSkeleton(child, nil)
		_ = child.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func finishEntry(parent *os.Root, name string, f File) error {
	stamp := time.Unix(0, f.MtimeNano)
	if err := parent.Chtimes(name, stamp, stamp); err != nil {
		return err
	}
	return parent.Chmod(name, os.FileMode(f.Mode).Perm())
}

func standIn(parent *os.Root, name, src string) error {
	dir, err := os.OpenRoot(filepath.Dir(src))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	in, err := fseffect.OpenReadChild(dir, filepath.Base(src))
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return os.ErrInvalid
	}
	cloned, err := fileclone.CloneInto(in, parent, name)
	if err != nil || cloned {
		return err
	}
	out, err := parent.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}
