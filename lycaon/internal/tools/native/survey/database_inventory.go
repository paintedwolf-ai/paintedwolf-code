package survey

import (
	"context"
	"errors"
	"maps"
	"os"
	"path"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
)

func (v *DatabaseView) settleCatalog(ctx context.Context) bool {
	v.settled = true
	if !repochange.Coverage(v.Root.Path).Complete {
		return false
	}
	settle := v.settleWatch
	if settle == nil {
		if !repochange.SettleProvesOrder() {
			return false
		}
		settle = repochange.SettleRootStatus
	}
	status := settle(ctx, v.Root.Path, safecmd.SurveyCatalogJoin)
	if ctx.Err() != nil {
		return false
	}
	return status == repochange.SettleQuiet && repochange.Coverage(v.Root.Path).Complete
}

// A catalog answers for listed entries. What a selection spells out beyond them
// is read from disk, so naming one file never indexes the tree around it.
//
// Only a settled, fresh watched generation on an ordered barrier can prove
// membership. The same visitor prunes both the live walk and the pinned
// catalog before materialization.
func (v *DatabaseView) walkSources(ctx context.Context, unlisted bool, visit func(sourcecatalog.Entry) sourcecatalog.WalkStep) error {
	if err := v.ignored.Err(); err != nil {
		return err
	}
	catalog := v.Catalog
	if catalog == nil {
		catalog = sourcecatalog.Process()
	}
	root := sourcecatalog.Root{ID: v.Root.ID, Path: v.Root.Path}
	useCatalog := v.catalogProven && !unlisted
	if useCatalog && !v.settled {
		useCatalog = v.settleCatalog(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if useCatalog {
		snap, fresh, err := catalog.ObserveWithin(ctx, v.Tools.Identity.ProjectID, []sourcecatalog.Root{root}, safecmd.SurveyCatalogJoin)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		snapEpoch, hasEpoch := snap.Epochs[root.ID]
		if err == nil && fresh && snap.State == sourcecatalog.StateReady &&
			!snap.Moving && !snap.RootBoundary && !snap.Refreshing &&
			repochange.Coverage(root.Path).Complete &&
			hasEpoch && repochange.EpochCurrent(root.Path, snapEpoch) {
			var expansionErr error
			err = snap.Walk(ctx, root.ID, ".", func(e sourcecatalog.Entry) sourcecatalog.WalkStep {
				step := visit(e)
				if step != sourcecatalog.WalkContinue || !e.IsDir || e.IsSymlink || (!e.Boundary && catalog.BoundaryPath(ctx, root.Path, e.Path, true) == "") {
					return step
				}
				subtree := sourcecatalog.Root{ID: root.ID + "\x00" + e.Path, Path: filepath.Join(root.Path, filepath.FromSlash(e.Path)), Within: root.Path}
				sub, openErr := catalog.ObserveDependencyScope(ctx, subtree)
				if openErr != nil || sub.State != sourcecatalog.StateReady || sub.RootBoundary || sub.Moving {
					expansionErr = graph.ErrInventoryPartial
					return sourcecatalog.WalkStop
				}
				stopped, partial := false, false
				expansionErr = sub.Walk(ctx, subtree.ID, ".", func(child sourcecatalog.Entry) sourcecatalog.WalkStep {
					child.Path = path.Join(e.Path, child.Path)
					action := visit(child)
					stopped = action == sourcecatalog.WalkStop
					partial = partial || child.Boundary && action == sourcecatalog.WalkContinue
					return action
				})
				if partial {
					expansionErr = graph.ErrInventoryPartial
				}
				if expansionErr != nil || stopped {
					return sourcecatalog.WalkStop
				}
				return sourcecatalog.WalkSkip
			})
			if expansionErr != nil {
				return expansionErr
			}
			return err
		}
	}
	return sandbox.SurveyWalk(ctx, root.Path, sandbox.SurveyOptions{IncludeHidden: true}, func(item sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		info, err := item.DirEntry.Info()
		if err != nil {
			return sandbox.SurveyStop, err
		}
		step := visit(sourcecatalog.Entry{Depth: item.Depth, Name: item.DirEntry.Name(), Path: item.Rel, IsDir: item.IsDir, IsSymlink: item.IsSymlink, Mode: uint32(info.Mode()), Size: info.Size()})
		switch step {
		case sourcecatalog.WalkStop:
			return sandbox.SurveyStop, nil
		case sourcecatalog.WalkSkip:
			return sandbox.SurveySkipDir, nil
		default:
			return sandbox.SurveyContinue, nil
		}
	})
}

func (v *DatabaseView) prepareContinuation(ctx context.Context) error {
	if v.catalogProven {
		v.catalogProven = v.settleCatalog(ctx)
		if err := ctx.Err(); err != nil {
			return err
		}
		if v.catalogProven {
			return nil
		}
	}
	if !repochange.EpochCurrent(v.Root.Path, v.epoch) {
		return graph.ErrRevoked
	}
	currentDrafts, currentBlocked, err := v.drafts(ctx)
	if err != nil || currentBlocked != v.blockedAtPin || !maps.Equal(currentDrafts, v.draftsAtPin) {
		return graph.ErrRevoked
	}
	return ctx.Err()
}

// confirmRead refuses to mix states of the project: what earlier statements and
// this one read must still be on disk. An unmoved change counter spares the
// comparison where it may be trusted. A moved one says nothing about the files
// read, because a report can arrive long after its write.
func (v *DatabaseView) confirmRead(ctx context.Context, initial bool, added map[string]*databaseCapture) error {
	epoch := repochange.CurrentEpoch(v.Root.Path)
	if epoch == v.epoch && (initial || v.catalogProven) {
		return nil
	}
	if err := v.verifyRead(ctx, added); err != nil {
		return err
	}
	v.epoch = epoch
	return nil
}

// verifyRead compares every file, absent path and complete listing of this view
// with the disk.
func (v *DatabaseView) verifyRead(ctx context.Context, added map[string]*databaseCapture) error {
	currentDrafts, currentBlocked, err := v.drafts(ctx)
	if err != nil || currentBlocked != v.blockedAtPin || !maps.Equal(currentDrafts, v.draftsAtPin) {
		return graph.ErrRevoked
	}
	root, err := v.pinned.open()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	module := map[string]*databaseCapture{}
	if v.module.item != nil {
		module["go.mod"] = v.module.item
	}
	for _, pinned := range []map[string]*databaseCapture{v.files, added, module} {
		for name, prev := range pinned {
			if _, isDraft := v.draftsAtPin[name]; isDraft {
				continue
			}
			if err := v.verifyPinned(ctx, root, name, prev); err != nil {
				return err
			}
		}
	}
	if err := v.verifyAbsentPaths(root); err != nil {
		return err
	}
	if err := v.verifyListings(ctx); err != nil {
		return err
	}
	return ctx.Err()
}

func (v *DatabaseView) verifyPinned(ctx context.Context, root *os.Root, name string, pinned *databaseCapture) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if pinned.seen.Known {
		if info, err := root.Lstat(filepath.FromSlash(name)); err == nil && fspath.ObserveFile(info) == pinned.seen {
			return nil
		}
	}
	h := v.heldText()
	h.mu.Lock()
	defer h.mu.Unlock()
	fresh, err := v.captureLocked(ctx, name)
	if err != nil {
		return graph.ErrRevoked
	}
	defer fresh.drop()
	if fresh.file != pinned.file {
		return graph.ErrRevoked
	}
	return nil
}

// verifyListings proves that no file has joined what was listed completely, the
// whole project or a prefix. Files that left or changed are caught by their own pins.
func (v *DatabaseView) verifyListings(ctx context.Context) error {
	var complete []scanSelection
	unlisted := false
	if v.loaded && v.indexErr == nil {
		complete = append(complete, scanSelection{})
	}
	for _, listing := range v.prefixes {
		if listing.err == nil {
			complete = append(complete, listing.sel)
			unlisted = unlisted || listing.sel.unlisted
		}
	}
	if len(complete) == 0 {
		return nil
	}
	joined := false
	err := v.walkSources(ctx, unlisted, func(e sourcecatalog.Entry) sourcecatalog.WalkStep {
		_, pinned := v.files[e.Path]
		step := sourcecatalog.WalkSkip
		for _, sel := range complete {
			if !sel.acceptsEntry(e) || v.admitEntry(sel, e) != sourcecatalog.WalkContinue {
				continue
			}
			step = sourcecatalog.WalkContinue
			if e.IsDir || pinned {
				break
			}
			taken, err := v.takes(ctx, sel, e.Path)
			if taken || err != nil {
				joined = true
				return sourcecatalog.WalkStop
			}
		}
		return step
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || joined {
		return graph.ErrRevoked
	}
	return nil
}

func (v *DatabaseView) verifyAbsentPaths(root *os.Root) error {
	for name, narrowErr := range v.narrow {
		if narrowErr != nil {
			continue
		}
		if _, pinned := v.files[name]; pinned {
			continue
		}
		if err := v.pinned.absent(root, name); err != nil {
			return err
		}
	}
	return nil
}
