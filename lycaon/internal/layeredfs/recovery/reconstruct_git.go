package recovery

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
)

func materializedPathForRoot(view *adapter.PreparedView, qp layeredfs.QualifiedPath) string {
	if view == nil || view.Facts.PreparationKind != adapter.PreparationMaterialized {
		return ""
	}
	for _, r := range view.Roots {
		if r.RootID == qp.RootID && r.WorkspacePath != "" {
			return filepath.Join(r.WorkspacePath, filepath.FromSlash(qp.Rel))
		}
	}
	return ""
}

func ensureParentDirsInCore(core *layeredfs.Core, qp layeredfs.QualifiedPath, matPath string) error {
	dir := filepath.ToSlash(filepath.Dir(qp.Rel))
	if dir == "" || dir == "." {
		return nil
	}
	parts := strings.Split(dir, "/")
	cur := ""
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if cur == "" {
			cur = p
		} else {
			cur = cur + "/" + p
		}
		qpDir := layeredfs.QualifiedPath{RootID: qp.RootID, Rel: cur}
		if _, err := core.Mkdir(qpDir, 0o755); err != nil {
			if !errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("recovery: ensure parent dir %s: %w", cur, err)
			}
			attr, statErr := core.Lstat(qpDir)
			if statErr != nil {
				return fmt.Errorf("recovery: stat parent dir %s: %w", cur, statErr)
			}
			if attr.Kind != layeredfs.EntryDirectory {
				return fmt.Errorf("recovery: ensure parent dir %s: %w", cur, syscall.ENOTDIR)
			}
		}
	}
	if matPath != "" {
		if err := os.MkdirAll(filepath.Dir(matPath), 0o755); err != nil {
			return fmt.Errorf("recovery: ensure materialized parent dir %s: %w", filepath.Dir(matPath), err)
		}
	}
	return nil
}

func mustRel(base, target string) string {
	r, err := filepath.Rel(filepath.FromSlash(base), filepath.FromSlash(target))
	if err != nil {
		return filepath.FromSlash(target)
	}
	return r
}

func restorePrivateGitToView(
	ctx context.Context,
	c *Coordinator,
	view *adapter.PreparedView,
	m checkpoint.Manifest,
) error {
	return applyPrivateGitSnapshotToView(ctx, c, view, m.WorkerID, m.PrivateGit)
}

// applyPrivateGitSnapshotToView restores each root's refs into that root's own private repository.
func applyPrivateGitSnapshotToView(
	ctx context.Context,
	c *Coordinator,
	view *adapter.PreparedView,
	_ string,
	pg checkpoint.PrivateGitSnapshot,
) error {
	if c.cfg.GitManager == nil || view == nil {
		return nil
	}
	secondaries := map[string]bool{}
	for _, r := range view.Roots {
		if r.RootID != view.PrimaryRootID {
			secondaries[r.RootID] = true
		}
	}
	if err := restoreRootGitRefs(ctx, c, view.ViewID, pg.HeadRef, pg.Refs); err != nil {
		return err
	}
	for rootID, root := range pg.Roots {
		if !secondaries[rootID] {
			continue
		}
		viewID := privategit.SecondaryViewID(view.ViewID, rootID)
		if err := restoreRootGitRefs(ctx, c, viewID, root.HeadRef, root.Refs); err != nil {
			return err
		}
	}
	return nil
}

func restoreRootGitRefs(ctx context.Context, c *Coordinator, viewID, headRef string, refs map[string]string) error {
	if len(refs) == 0 && headRef == "" {
		return nil
	}
	if _, err := c.cfg.GitManager.InitRepo(ctx, viewID, "."); err != nil {
		return fmt.Errorf("recovery: prepare private git on %s: %w", viewID, err)
	}

	gitExec := privategit.NewGitExecutor(c.cfg.GitManager, viewID)
	refNames := make([]string, 0, len(refs))
	for ref := range refs {
		refNames = append(refNames, ref)
	}
	sort.Strings(refNames)
	for _, ref := range refNames {
		oid := refs[ref]
		if oid == "" {
			continue
		}
		if _, err := gitExec.Run(ctx, ".", "update-ref", ref, oid); err != nil {
			return fmt.Errorf("recovery: update-ref %s on %s: %w", ref, viewID, err)
		}
	}
	headOID := refs[headRef]
	if headOID == "" {
		headOID = refs["HEAD"]
	}
	if headRef != "" {
		if headOID != "" {
			if _, err := gitExec.Run(ctx, ".", "update-ref", headRef, headOID); err != nil {
				return fmt.Errorf("recovery: update-ref %s on %s: %w", headRef, viewID, err)
			}
		}
		if _, err := gitExec.Run(ctx, ".", "symbolic-ref", "HEAD", headRef); err != nil {
			return fmt.Errorf("recovery: symbolic-ref HEAD %s on %s: %w", headRef, viewID, err)
		}
	} else if headOID != "" {
		if _, err := gitExec.Run(ctx, ".", "update-ref", "--no-deref", "HEAD", headOID); err != nil {
			return fmt.Errorf("recovery: update-ref HEAD on %s: %w", viewID, err)
		}
	}
	if headOID != "" {
		if _, err := gitExec.Run(ctx, ".", "read-tree", headOID); err != nil {
			return fmt.Errorf("recovery: read-tree %s on %s: %w", headOID, viewID, err)
		}
	}
	return nil
}
