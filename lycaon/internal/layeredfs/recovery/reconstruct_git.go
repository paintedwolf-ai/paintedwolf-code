package recovery

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"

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

	updates := make(map[string]string, len(refs))
	for ref, oid := range refs {
		if oid == "" || ref == checkpoint.DetachedHeadRef {
			continue
		}
		updates[ref] = oid
	}
	headOID := refs[headRef]
	if headOID == "" {
		headOID = refs[checkpoint.DetachedHeadRef]
	}
	if err := privategit.NewGitExecutor(c.cfg.GitManager, viewID).RestoreState(ctx, rel, privategit.RestoreGitState{
		HeadRef:        headRef,
		HeadOID:        headOID,
		Refs:           updates,
		Stashes:        toPrivateStashes(stashes),
		StagedIndex:    toPrivateIndex(stagedIndex),
		StagedIndexSet: stagedIndexSet,
	}); err != nil {
		return fmt.Errorf("recovery: restore git state on %s: %w", viewID, err)
	}
	return nil
}
