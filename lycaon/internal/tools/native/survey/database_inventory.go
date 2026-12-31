package survey

import (
	"context"
	"maps"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

// Membership is a live walk. Only the content proof can avoid a read.
func (v *DatabaseView) walkSources(ctx context.Context, visit func(sourcecatalog.Entry) sourcecatalog.WalkStep) error {
	if err := v.ignored.Err(); err != nil {
		return err
	}
	return sandbox.SurveyWalk(ctx, v.Root.Path, sandbox.SurveyOptions{IncludeHidden: true}, func(item sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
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

// verifyRead compares every file, absent path and complete listing of this view
// with the disk.
func (v *DatabaseView) verifyRead(ctx context.Context, added map[string]*databaseCapture, pending ...scanSelection) error {
	currentDrafts, err := v.drafts(ctx)
	if err != nil || !maps.Equal(currentDrafts, v.draftsAtPin) {
		return graph.ErrRevoked
	}
	root, err := v.pinned.open()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for _, pinned := range []map[string]*databaseCapture{v.files, added} {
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
	if err := v.verifyMarkers(root); err != nil {
		return err
	}
	if err := v.verifyListings(ctx, added, pending...); err != nil {
		return err
	}
	return ctx.Err()
}

func (v *DatabaseView) verifyPinned(ctx context.Context, root *os.Root, name string, pinned *databaseCapture) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := root.Lstat(filepath.FromSlash(name))
	if err != nil {
		// os.Root does not expose its escape error. Prove a path replacement
		// from the directory entries without following any new link.
		if v.pinned.absent(root, name) == nil {
			return graph.ErrRevoked
		}
		return pinnedReadError(ctx, err)
	}
	if !info.Mode().IsRegular() {
		return graph.ErrRevoked
	}
	if pinned.seen.Known && fspath.ObserveFile(info) == pinned.seen {
		return nil
	}
	h := v.heldText()
	h.mu.Lock()
	defer h.mu.Unlock()
	fresh, err := v.captureLocked(ctx, name)
	if err != nil {
		return pinnedReadError(ctx, err)
	}
	defer fresh.drop()
	if fresh.file != pinned.file {
		return graph.ErrRevoked
	}
	return nil
}

// verifyListings proves that no file has joined what was listed completely, the
// whole project or a prefix. Files that left or changed are caught by their own pins.
func (v *DatabaseView) verifyListings(ctx context.Context, added map[string]*databaseCapture, pending ...scanSelection) error {
	var complete []scanSelection
	if v.loaded && v.indexErr == nil {
		complete = append(complete, scanSelection{})
	}
	for _, listing := range v.prefixes {
		if listing.err == nil {
			complete = append(complete, listing.sel)
		}
	}
	complete = append(complete, pending...)
	if len(complete) == 0 {
		return nil
	}
	joined := false
	err := v.walkSources(ctx, func(e sourcecatalog.Entry) sourcecatalog.WalkStep {
		_, pinned := v.files[e.Path]
		if !pinned {
			_, pinned = added[e.Path]
		}
		if !e.IsDir && pinned {
			return sourcecatalog.WalkContinue
		}
		step := sourcecatalog.WalkSkip
		for _, sel := range complete {
			if !sel.acceptsEntry(e) || v.admitEntry(sel, e) != sourcecatalog.WalkContinue {
				continue
			}
			step = sourcecatalog.WalkContinue
			if e.IsDir {
				break
			}
			if !v.admitsPath(sel, e.Path) {
				continue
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

func (v *DatabaseView) verifyMarkers(root *os.Root) error {
	for dir, want := range v.markers {
		if want == graph.PackageMarkerUnknown {
			continue
		}
		marker := dir + "/__init__.py"
		if draft, ok := v.draftsAtPin[marker]; ok && draft.ID != "" {
			continue
		}
		if _, pinned := v.files[marker]; pinned {
			continue
		}
		if v.probeMarker(root, dir) != want {
			return graph.ErrRevoked
		}
	}
	return nil
}
