package recovery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"

	"github.com/lycaon/lycaon/internal/layeredfs"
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

// applyPrivateGitSnapshotToView restores the refs, tags, stashes, and staged index of each repository into the view's private one.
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
	if err := restoreGitRefs(ctx, c, view.ViewID, ".", pg.HeadRef, pg.Refs, pg.Stashes, pg.StagedIndex, pg.StagedIndexSet); err != nil {
		return err
	}
	for key, saved := range pg.Roots {
		rootID, rel, err := checkpoint.SplitRepositoryKey(key)
		if err != nil {
			return err
		}
		viewID := view.ViewID
		if secondaries[rootID] {
			viewID = privategit.SecondaryViewID(view.ViewID, rootID)
		} else if rootID != view.PrimaryRootID {
			continue
		}
		if saved.Made {
			if err := restoreMadeRepository(ctx, c, view, layeredfs.QualifiedPath{RootID: rootID, Rel: rel}, saved); err != nil {
				return err
			}
			continue
		}
		if err := restoreGitRefs(ctx, c, viewID, rel, saved.HeadRef, saved.Refs, saved.Stashes, saved.StagedIndex, saved.StagedIndexSet); err != nil {
			return err
		}
	}
	return nil
}

// restoreMadeRepository gives the worker a repository of its own back, with our settings.
func restoreMadeRepository(ctx context.Context, c *Coordinator, view *adapter.PreparedView, at layeredfs.QualifiedPath, saved checkpoint.RootGitRefs) error {
	built, done, err := c.cfg.GitManager.BuildRepository(ctx, saved.HeadRef, saved.Refs, true)
	if err != nil {
		return err
	}
	defer done()
	w := newEntryWriter(c.cfg.CheckpointStore, view, nil)
	err = filepath.WalkDir(built, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(built, name)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entry := checkpoint.ManifestEntry{
			Path: layeredfs.QualifiedPath{RootID: at.RootID, Rel: path.Join(at.Rel, ".git", filepath.ToSlash(rel))},
			Kind: layeredfs.KindFromMode(info.Mode()),
		}
		entry.Final.Mode, entry.Final.ModTime, entry.Final.Size = info.Mode(), info.ModTime(), info.Size()
		return w.apply(entry, func() ([]byte, error) { return os.ReadFile(name) })
	})
	return errors.Join(err, w.finish())
}

func restoreGitRefs(
	ctx context.Context,
	c *Coordinator,
	viewID, rel, headRef string,
	refs map[string]string,
	stashes []checkpoint.GitStashEntry,
	stagedIndex []checkpoint.GitIndexEntry,
	stagedIndexSet bool,
) error {
	if len(refs) == 0 && headRef == "" && len(stashes) == 0 && !stagedIndexSet {
		return nil
	}
	if _, err := c.cfg.GitManager.InitRepo(ctx, viewID, rel); err != nil {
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
		if oid == "" || ref == checkpoint.DetachedHeadRef {
			continue
		}
		if _, err := gitExec.Run(ctx, rel, "update-ref", ref, oid); err != nil {
			return fmt.Errorf("recovery: update-ref %s on %s: %w", ref, viewID, err)
		}
	}
	headOID := refs[headRef]
	if headOID == "" {
		headOID = refs[checkpoint.DetachedHeadRef]
	}
	if headRef != "" {
		if headOID != "" {
			if _, err := gitExec.Run(ctx, rel, "update-ref", headRef, headOID); err != nil {
				return fmt.Errorf("recovery: update-ref %s on %s: %w", headRef, viewID, err)
			}
		}
		if _, err := gitExec.Run(ctx, rel, "symbolic-ref", "HEAD", headRef); err != nil {
			return fmt.Errorf("recovery: symbolic-ref HEAD %s on %s: %w", headRef, viewID, err)
		}
	} else if headOID != "" {
		if _, err := gitExec.Run(ctx, rel, "update-ref", "--no-deref", "HEAD", headOID); err != nil {
			return fmt.Errorf("recovery: update-ref HEAD on %s: %w", viewID, err)
		}
	}
	if len(stashes) > 0 {
		if _, err := gitExec.Run(ctx, rel, "stash", "clear"); err != nil {
			return fmt.Errorf("recovery: clear stashes on %s: %w", viewID, err)
		}
		// Restore oldest-first so stash@{0} is the newest entry, matching the saved stack.
		for i := len(stashes) - 1; i >= 0; i-- {
			st := stashes[i]
			if st.OID == "" {
				continue
			}
			msg := st.Message
			if msg == "" {
				msg = "stash"
			}
			if _, err := gitExec.Run(ctx, rel, "stash", "store", "-m", msg, st.OID); err != nil {
				return fmt.Errorf("recovery: stash store %s on %s: %w", st.OID, viewID, err)
			}
		}
	}
	if stagedIndexSet {
		if _, err := gitExec.Run(ctx, rel, "read-tree", "--empty"); err != nil {
			return fmt.Errorf("recovery: clear index on %s: %w", viewID, err)
		}
		if len(stagedIndex) > 0 {
			var info bytes.Buffer
			for _, entry := range stagedIndex {
				fmt.Fprintf(&info, "%s %s %d\t%s\x00", entry.Mode, entry.OID, entry.Stage, entry.Path)
			}
			if _, err := gitExec.RunWithInput(ctx, rel, info.Bytes(), "update-index", "-z", "--index-info"); err != nil {
				return fmt.Errorf("recovery: restore staged index on %s: %w", viewID, err)
			}
		}
	} else if headOID != "" {
		if _, err := gitExec.Run(ctx, rel, "read-tree", headOID); err != nil {
			return fmt.Errorf("recovery: read-tree %s on %s: %w", headOID, viewID, err)
		}
	}
	return nil
}
