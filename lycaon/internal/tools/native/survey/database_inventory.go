package survey

import (
	"context"
	"errors"
	"path"
	"path/filepath"
	"runtime"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
)

// platformWatchBarrierOrdered reports whether SettleRootStatus proves FIFO
// delivery of prior local filesystem mutations on this platform. Only Linux
// inotify provides an ordered sentinel barrier; Darwin FSEvents can deliver
// sentinel events ahead of earlier creates, unlinks, or renames.
func platformWatchBarrierOrdered() bool {
	return runtime.GOOS == "linux"
}

func (v *DatabaseView) settleCatalog(ctx context.Context) bool {
	v.settled = true
	if !repochange.Coverage(v.Root.Path).Complete {
		return false
	}
	settle := v.settleWatch
	if settle == nil {
		if !platformWatchBarrierOrdered() {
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

// Only a settled, fresh watched generation on an ordered barrier can prove
// membership. The same visitor prunes both the live walk and the pinned
// catalog before materialization.
func (v *DatabaseView) walkSources(ctx context.Context, visit func(sourcecatalog.Entry) sourcecatalog.WalkStep) error {
	if err := v.ignored.Err(); err != nil {
		return err
	}
	catalog := v.Catalog
	if catalog == nil {
		catalog = sourcecatalog.Process()
	}
	root := sourcecatalog.Root{ID: v.Root.ID, Path: v.Root.Path}
	useCatalog := v.watched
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
