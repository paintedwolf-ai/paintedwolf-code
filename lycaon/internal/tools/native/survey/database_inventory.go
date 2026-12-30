package survey

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
)

// Only a settled watched generation can prove membership. The same visitor
// prunes both the live walk and the pinned catalog before materialization.
func (v *DatabaseView) walkSources(ctx context.Context, visit func(sourcecatalog.Entry) sourcecatalog.WalkStep) error {
	if err := v.ignored.Err(); err != nil {
		return err
	}
	catalog := v.Catalog
	if catalog == nil {
		catalog = sourcecatalog.Process()
	}
	root := sourcecatalog.Root{ID: v.Root.ID, Path: v.Root.Path}
	if v.watched {
		snap, settled, err := catalog.ObserveWithin(ctx, v.Tools.Identity.ProjectID, []sourcecatalog.Root{root}, safecmd.SurveyCatalogJoin)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if err == nil && settled && snap.State == sourcecatalog.StateReady && !snap.Moving && !snap.RootBoundary && !snap.Refreshing {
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
	currentDrafts, currentBlocked, err := v.drafts(ctx)
	if err != nil {
		return classifyViewError(ctx, err)
	}
	if currentBlocked != v.blockedAtPin || !maps.Equal(currentDrafts, v.draftsAtPin) {
		return graph.ErrRevoked
	}
	return ctx.Err()
}

type manifestState struct {
	goMod  bool
	goWork bool
	vendor bool
}

const confirmReadSettleWait = 750 * time.Millisecond

// confirmRead refuses to mix states of the project: what earlier statements and
// this one read must still be on disk. Skipping the disk comparison requires
// that the folder stayed fully watched throughout, the watcher barrier settles
// quiet after the last read, and the change counter has not moved. Everything
// else reads and compares without waiting for reports.
func (v *DatabaseView) confirmRead(ctx context.Context, selected string, added map[string]databaseCapture, addedMarkers map[string]graph.PackageMarker, moduleItem databaseCapture, manifests manifestState, completeListing bool) error {
	if err := v.checkMarkerConsistency(addedMarkers, completeListing); err != nil {
		return err
	}
	settle := v.settleRoot
	if settle == nil {
		settle = repochange.SettleRootStatus
	}
	complete := repochange.Coverage(v.Root.Path).Complete
	if !complete {
		v.watched = false
	}
	if v.watched && complete {
		if settle(ctx, v.Root.Path, confirmReadSettleWait) == repochange.SettleQuiet &&
			repochange.Coverage(v.Root.Path).Complete &&
			repochange.CurrentEpoch(v.Root.Path) == v.epoch {
			return nil
		}
		if !repochange.Coverage(v.Root.Path).Complete {
			v.watched = false
		}
	}
	epoch := repochange.CurrentEpoch(v.Root.Path)
	if err := v.verifyRead(ctx, selected, added, addedMarkers, moduleItem, manifests, completeListing); err != nil {
		return err
	}
	v.epoch = epoch
	return nil
}

func (v *DatabaseView) checkMarkerConsistency(addedMarkers map[string]graph.PackageMarker, completeListing bool) error {
	for dir, state := range addedMarkers {
		if prev, ok := v.markers[dir]; ok && prev != graph.PackageMarkerUnknown && prev != state {
			return graph.ErrRevoked
		}
	}
	if completeListing {
		for dir, prev := range v.markers {
			if prev != graph.PackageMarkerPresent {
				continue
			}
			if draft, ok := v.draftsAtPin[dir+"/__init__.py"]; ok && draft.ID != "" {
				continue
			}
			if addedMarkers[dir] != graph.PackageMarkerPresent {
				return graph.ErrRevoked
			}
		}
	}
	return nil
}

// verifyRead compares every file, marker, absent path and complete listing of
// this view with the disk.
func (v *DatabaseView) verifyRead(ctx context.Context, selected string, added map[string]databaseCapture, addedMarkers map[string]graph.PackageMarker, moduleItem databaseCapture, manifests manifestState, completeListing bool) error {
	currentDrafts, currentBlocked, err := v.drafts(ctx)
	if err != nil {
		return classifyViewError(ctx, err)
	}
	if currentBlocked != v.blockedAtPin || !maps.Equal(currentDrafts, v.draftsAtPin) {
		return graph.ErrRevoked
	}
	root, err := v.openVerifiedRoot(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	module := map[string]databaseCapture{}
	if moduleItem.close != nil {
		module["go.mod"] = moduleItem
	}
	for _, pinned := range []map[string]databaseCapture{v.files, added, module} {
		for name, prev := range pinned {
			if _, isDraft := v.draftsAtPin[name]; isDraft {
				continue
			}
			if err := v.verifyPinned(ctx, root, name, prev); err != nil {
				return err
			}
		}
	}
	if !completeListing {
		if err := v.verifyMarkers(ctx, root, addedMarkers); err != nil {
			return err
		}
	}
	if err := v.verifyAbsentPaths(ctx, root, selected, added); err != nil {
		return err
	}
	if completeListing {
		if err := v.verifyListings(ctx, added, addedMarkers, manifests); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (v *DatabaseView) verifyMarkers(ctx context.Context, root *os.Root, addedMarkers map[string]graph.PackageMarker) error {
	cache := &dirListingCache{}
	checked := map[string]bool{}
	for _, pinned := range []map[string]graph.PackageMarker{v.markers, addedMarkers} {
		for dir, state := range pinned {
			if state == graph.PackageMarkerUnknown || checked[dir] {
				continue
			}
			checked[dir] = true
			marker := dir + "/__init__.py"
			if draft, ok := v.draftsAtPin[marker]; ok && draft.ID != "" {
				continue
			}
			if !v.admitsPath(marker) {
				if state == graph.PackageMarkerPresent {
					return graph.ErrRevoked
				}
				continue
			}
			present, err := lookupRegularFileCached(ctx, root, marker, cache)
			if err != nil {
				return classifyViewError(ctx, err)
			}
			if (state == graph.PackageMarkerPresent) != present {
				return graph.ErrRevoked
			}
		}
	}
	return nil
}

func (v *DatabaseView) verifyPinned(ctx context.Context, root *os.Root, name string, pinned databaseCapture) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if pinned.file.Size > graph.MaxFileBytes {
		info, err := root.Lstat(name)
		if err != nil {
			return classifyViewError(ctx, err)
		}
		if !info.Mode().IsRegular() || info.Size() != pinned.file.Size {
			return graph.ErrRevoked
		}
		return nil
	}
	fresh, err := v.capture(ctx, name, tools.EditorDocumentState{})
	if err != nil {
		return classifyViewError(ctx, err)
	}
	defer fresh.close()
	if fresh.file != pinned.file {
		return graph.ErrRevoked
	}
	return nil
}

// verifyListings proves that no admitted source file, package marker, or
// module manifest has joined or left a complete listing on disk. Files that
// left or changed are caught by their own pins.
func (v *DatabaseView) verifyListings(ctx context.Context, added map[string]databaseCapture, addedMarkers map[string]graph.PackageMarker, manifests manifestState) error {
	joined := false
	var seen manifestState
	seenMarkers := map[string]bool{}
	err := sandbox.SurveyWalk(ctx, v.Root.Path, sandbox.SurveyOptions{IncludeHidden: true}, func(item sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		info, err := item.DirEntry.Info()
		if err != nil {
			return sandbox.SurveyStop, err
		}
		switch item.Rel {
		case "go.work":
			seen.goWork = true
		case "vendor":
			seen.vendor = true
		}
		if item.IsSymlink || !v.admitsEntry(item.Rel, item.IsDir) {
			return sandbox.SurveySkipDir, nil
		}
		if item.IsDir {
			return sandbox.SurveyContinue, nil
		}
		if !info.Mode().IsRegular() {
			return sandbox.SurveyContinue, nil
		}
		if path.Base(item.Rel) == "__init__.py" {
			if dir := path.Dir(item.Rel); dir != "." {
				if addedMarkers[dir] != graph.PackageMarkerPresent {
					joined = true
					return sandbox.SurveyStop, nil
				}
				seenMarkers[dir] = true
			}
		}
		if item.Rel == "go.mod" {
			seen.goMod = true
			return sandbox.SurveyContinue, nil
		}
		if !databaseLanguage(item.Rel) {
			return sandbox.SurveyContinue, nil
		}
		if _, ok := v.files[item.Rel]; ok {
			return sandbox.SurveyContinue, nil
		}
		if _, ok := added[item.Rel]; ok {
			return sandbox.SurveyContinue, nil
		}
		joined = true
		return sandbox.SurveyStop, nil
	})
	if err != nil {
		return classifyViewError(ctx, err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if joined || seen != manifests {
		return graph.ErrRevoked
	}
	for _, pinned := range []map[string]graph.PackageMarker{v.markers, addedMarkers} {
		for dir, state := range pinned {
			if state == graph.PackageMarkerUnknown {
				continue
			}
			if draft, ok := v.draftsAtPin[dir+"/__init__.py"]; ok && draft.ID != "" {
				continue
			}
			if (state == graph.PackageMarkerPresent) != seenMarkers[dir] {
				return graph.ErrRevoked
			}
		}
	}
	return nil
}

// Only a completed path lookup with no capture establishes absence.
func (v *DatabaseView) provedAbsent(name string) bool {
	err, seen := v.narrow[name]
	_, captured := v.files[name]
	return seen && err == nil && !captured
}

func (v *DatabaseView) verifyAbsentPaths(ctx context.Context, root *os.Root, selected string, added map[string]databaseCapture) error {
	for name := range v.narrow {
		if v.provedAbsent(name) && v.acceptsSource(name) {
			if err := verifyAbsent(ctx, root, name); err != nil {
				return err
			}
		}
	}
	if _, captured := added[selected]; selected != "" && !captured && v.acceptsSource(selected) {
		return verifyAbsent(ctx, root, selected)
	}
	return nil
}

// A case-insensitive lookup can resolve a different spelling. Match the
// directory entries used by the source walk before trusting a positive lookup.
func listedName(ctx context.Context, dir *os.Root, name string) (bool, error) {
	f, err := dir.Open(".")
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		names, err := f.Readdirnames(256)
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		if slices.Contains(names, name) {
			return true, nil
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
	}
}

type dirListingCache struct {
	entries map[string]map[string]bool
}

func (c *dirListingCache) has(ctx context.Context, dir *os.Root, dirPath, name string) (bool, error) {
	names, ok := c.entries[dirPath]
	if !ok {
		listed, err := listDirEntries(ctx, dir)
		if err != nil {
			return false, err
		}
		if c.entries == nil {
			c.entries = map[string]map[string]bool{}
		}
		c.entries[dirPath] = listed
		names = listed
	}
	return names[name], nil
}

func listDirEntries(ctx context.Context, dir *os.Root) (map[string]bool, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	entries := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		names, err := f.Readdirnames(256)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		for _, name := range names {
			entries[name] = true
		}
		if errors.Is(err, io.EOF) {
			return entries, nil
		}
	}
}

// lookupRegularFile descends component by component under root, checking exact
// directory entries with listedName and refusing symbolic links. It returns
// true only when the exact path names a regular file.
func lookupRegularFile(ctx context.Context, root *os.Root, name string) (bool, error) {
	return lookupRegularFileCached(ctx, root, name, nil)
}

func lookupRegularFileCached(ctx context.Context, root *os.Root, name string, cache *dirListingCache) (bool, error) {
	parts := strings.Split(name, "/")
	dir := root
	dirPath := "."
	defer func() {
		if dir != root {
			_ = dir.Close()
		}
	}()
	for i, part := range parts {
		var listed bool
		var err error
		if cache != nil {
			listed, err = cache.has(ctx, dir, dirPath, part)
		} else {
			listed, err = listedName(ctx, dir, part)
		}
		if err != nil {
			return false, err
		}
		if !listed {
			return false, nil
		}
		info, err := dir.Lstat(part)
		if err != nil {
			return false, err
		}
		if i == len(parts)-1 {
			return info.Mode()&fs.ModeSymlink == 0 && info.Mode().IsRegular(), nil
		}
		if !info.IsDir() {
			return false, nil
		}
		next, err := openSameDirectory(dir.OpenRoot, part, info)
		if err != nil {
			return false, err
		}
		if dir != root {
			_ = dir.Close()
		}
		dir = next
		if dirPath == "." {
			dirPath = part
		} else {
			dirPath += "/" + part
		}
	}
	return false, nil
}

// verifyAbsent proves that name still leads to no regular file. It holds each
// directory open while it looks at the next component, so replacing an
// ancestor cannot redirect the check, and it never follows a symbolic link.
func verifyAbsent(ctx context.Context, root *os.Root, name string) error {
	parts := strings.Split(name, "/")
	dir := root
	defer func() {
		if dir != root {
			_ = dir.Close()
		}
	}()
	for i, part := range parts {
		info, err := dir.Lstat(part)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return classifyViewError(ctx, err)
		}
		listed, err := listedName(ctx, dir, part)
		if err != nil {
			return classifyViewError(ctx, err)
		}
		if !listed {
			return nil
		}
		if i == len(parts)-1 {
			if info.Mode().IsRegular() {
				return graph.ErrRevoked
			}
			return nil
		}
		if !info.IsDir() {
			return nil
		}
		next, err := openSameDirectory(dir.OpenRoot, part, info)
		if err != nil {
			return classifyViewError(ctx, err)
		}
		if dir != root {
			_ = dir.Close()
		}
		dir = next
	}
	return nil
}

// pinRootIdentity records which directory was admitted as the root without
// holding it open between statements.
func (v *DatabaseView) pinRootIdentity(ctx context.Context) error {
	root, err := os.OpenRoot(v.Root.Path)
	if err != nil {
		return classifyViewError(ctx, err)
	}
	defer func() { _ = root.Close() }()
	info, err := root.Stat(".")
	if err != nil {
		return classifyViewError(ctx, err)
	}
	v.rootIdentity = info
	return nil
}

// openVerifiedRoot opens the root only while its path still names the
// directory that was admitted.
func (v *DatabaseView) openVerifiedRoot(ctx context.Context) (*os.Root, error) {
	if v.rootIdentity == nil {
		return nil, graph.ErrRevoked
	}
	root, err := openSameDirectory(os.OpenRoot, v.Root.Path, v.rootIdentity)
	if err != nil {
		return nil, classifyViewError(ctx, err)
	}
	return root, nil
}

var errDirectoryReplaced = errors.New("directory was replaced")

func openSameDirectory(open func(string) (*os.Root, error), name string, want fs.FileInfo) (*os.Root, error) {
	dir, err := open(name)
	if err != nil {
		return nil, err
	}
	got, err := dir.Stat(".")
	if err == nil && !os.SameFile(got, want) {
		err = errDirectoryReplaced
	}
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}
