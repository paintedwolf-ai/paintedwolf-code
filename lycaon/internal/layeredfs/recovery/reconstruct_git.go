package recovery

import (
	"context"
	"fmt"
	"sort"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
)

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
