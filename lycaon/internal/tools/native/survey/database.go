package survey

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// DatabaseView reuses the same project inventory, access filters and revision
// owners as source queries. It pins only admitted editor and disk revisions.
type DatabaseView struct {
	module        moduleRequest
	IdentityValue graph.Identity
	Root          projectroot.RootRef
	Tools         tools.ToolContext
	Catalog       *sourcecatalog.Catalog
	Scope         sandbox.CompiledReadScope
	Boundary      *sandbox.Boundary
	Memory        *toolcontract.ProgramMemory
	Digests       *workspace.DigestCache
	Capture       func(context.Context, string) (string, func(), error)
	PinnedAt      time.Time
	files         map[string]databaseCapture
	markers       map[string]graph.PackageMarker
	loaded        bool
	walkComplete  bool
	narrow        map[string]error
	draftsAtPin   map[string]tools.EditorDocumentState
	blockedAtPin  bool
	rootIdentity  fs.FileInfo
	history       *historyView
	index         []graph.File
	indexErr      error
	ignored       *sourcescope.Scope
	meta          *graph.SnapshotMeta
}

func (v *DatabaseView) Identity() graph.Identity { return v.IdentityValue }

// SnapshotMeta reads the file index status once, without waiting for discovery.
func (v *DatabaseView) SnapshotMeta(ctx context.Context) graph.SnapshotMeta {
	if v.meta != nil {
		return *v.meta
	}
	meta := graph.SnapshotMeta{}
	if !v.PinnedAt.IsZero() {
		meta.GeneratedAt = v.PinnedAt.UTC().Format(time.RFC3339)
	}
	if v.Catalog != nil {
		status, err := v.Catalog.Trees.IndexStatus(ctx, v.Tools.Identity.ProjectID, sourcecatalog.Root{ID: v.Root.ID, Path: v.Root.Path})
		if err == nil {
			refreshing := status.Error == "" && (!status.Complete || status.Refreshing)
			meta.Refreshing = &refreshing
		}
	}
	v.meta = &meta
	return meta
}

// HasGitRepository reports whether this root resides in a Git repository.
func (v *DatabaseView) HasGitRepository(context.Context) bool {
	_, ok := gitrepo.Discover(v.Root.Path)
	return ok
}

func (v *DatabaseView) validateScope(ctx context.Context) error {
	scope, err := v.Boundary.CompileReadScope(ctx, v.Root.Path, v.Tools.ProfileID())
	if err != nil {
		return classifyAccessError(ctx, err)
	}
	if scope.Key != v.Scope.Key {
		return graph.ErrRevoked
	}
	return ctx.Err()
}

func (v *DatabaseView) Validate(ctx context.Context) error {
	if err := v.validateScope(ctx); err != nil {
		return err
	}
	if err := v.Tools.Host.Databases.Guard(ctx, []string{v.IdentityValue.RootID}, func() error { return nil }); err != nil {
		return err
	}
	// Revalidate at the graph's delivery barriers, never once per file.
	// A new draft must invalidate a previously disk-only pin as well.
	if v.draftsAtPin != nil {
		current, blocked, err := v.drafts(ctx)
		if err != nil {
			return classifyViewError(ctx, err)
		}
		if blocked != v.blockedAtPin || !maps.Equal(current, v.draftsAtPin) {
			return graph.ErrRevoked
		}
	}
	return ctx.Err()
}

func (v *DatabaseView) Files(ctx context.Context) ([]graph.File, error) {
	if v.loaded {
		return v.inventory(ctx)
	}
	return v.scan(ctx, "")
}

// FilesAt receives a planner-proven equality, never a glob. Prune siblings
// before capture and retain the same draft revisions for later statements.
func (v *DatabaseView) FilesAt(ctx context.Context, name string) ([]graph.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err, seen := v.narrow[name]; seen || v.loaded {
		if v.loaded {
			err = v.indexErr
		}
		if item, ok := v.files[name]; ok {
			return []graph.File{item.file}, err
		}
		return nil, err
	}
	if name == "" || name == "." || !fs.ValidPath(name) {
		return nil, graph.ErrRevoked
	}
	return v.scan(ctx, name)
}

type scanCollection struct {
	files         []graph.File
	added         map[string]databaseCapture
	markers       map[string]graph.PackageMarker
	moduleItem    databaseCapture
	manifests     manifestState
	pinModule     bool
	moduleBlocked bool
	partial       bool
	maxFilesHit   bool
	revoked       bool
	walkErr       error
}

func (c *scanCollection) closeTentative() {
	for _, s := range c.added {
		s.close()
	}
	if c.moduleItem.close != nil {
		c.moduleItem.close()
	}
}

func (v *DatabaseView) scan(ctx context.Context, selected string) ([]graph.File, error) {
	// Resolve the profile once per admitted scan. Recheck its scope before
	// the first open. The graph retains the original context for every
	// delivery barrier, including when this scan supplied cached results.
	ctx, err := v.Boundary.WithToolProfileSnapshot(ctx, v.Tools.ProfileID())
	if err != nil {
		return nil, classifyAccessError(ctx, err)
	}
	if err := v.validateScope(ctx); err != nil {
		return nil, err
	}
	v.ensureScope()
	initial := v.files == nil
	if initial {
		if err := v.pinRootIdentity(ctx); err != nil {
			return nil, err
		}
		drafts, blocked, err := v.drafts(ctx)
		if err != nil {
			return nil, classifyViewError(ctx, err)
		}
		v.files = map[string]databaseCapture{}
		v.markers = map[string]graph.PackageMarker{}
		v.narrow = map[string]error{}
		v.draftsAtPin = drafts
		v.blockedAtPin = blocked
		v.module.blocked = blocked
	} else if err := v.prepareContinuation(ctx); err != nil {
		return nil, err
	}
	drafts := map[string]tools.EditorDocumentState{}
	if selected == "" {
		drafts = maps.Clone(v.draftsAtPin)
	} else if state, ok := v.draftsAtPin[selected]; ok {
		drafts[selected] = state
	}
	moduleDraft := drafts["go.mod"]
	delete(drafts, "go.mod")
	res := v.collectScan(ctx, selected, drafts, moduleDraft)
	if res.revoked || errors.Is(res.walkErr, fs.ErrNotExist) {
		res.closeTentative()
		return nil, graph.ErrRevoked
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		res.closeTentative()
		return nil, ctxErr
	}
	if selected == "" && res.pinModule && !res.partial && res.walkErr == nil {
		for _, file := range res.files {
			if file.Lang == "go" && !strings.Contains(file.Path, "/") {
				res.moduleItem, res.moduleBlocked = v.captureModule(ctx, moduleDraft, res.moduleBlocked)
				break
			}
		}
	}
	complete := !res.partial && res.walkErr == nil
	confirmSelected := ""
	if complete {
		confirmSelected = selected
	}
	if confirmErr := v.confirmRead(ctx, confirmSelected, res.added, res.markers, res.moduleItem, res.manifests, complete && selected == ""); confirmErr != nil {
		res.closeTentative()
		return nil, confirmErr
	}
	maps.Copy(v.files, res.added)
	for dir, state := range res.markers {
		if prev, ok := v.markers[dir]; !ok || prev == graph.PackageMarkerUnknown {
			v.markers[dir] = state
		}
	}
	v.module.blocked = res.moduleBlocked
	if res.moduleItem.close != nil {
		v.module.item = res.moduleItem
	}
	if selected != "" {
		if res.walkErr != nil || res.partial {
			v.narrow[selected] = graph.ErrInventoryPartial
		} else {
			v.narrow[selected] = nil
		}
		return res.files, v.narrow[selected]
	}
	v.walkComplete = res.walkErr == nil && !res.maxFilesHit && !v.blockedAtPin
	return v.remember(ctx, res.files, res.walkErr != nil || res.partial)
}

func (v *DatabaseView) collectScan(ctx context.Context, selected string, drafts map[string]tools.EditorDocumentState, moduleDraft tools.EditorDocumentState) scanCollection {
	res := scanCollection{
		added:         map[string]databaseCapture{},
		markers:       map[string]graph.PackageMarker{},
		pinModule:     moduleDraft.Absent,
		moduleBlocked: v.module.blocked,
	}
	var root *os.Root
	if v.Digests != nil {
		opened, err := v.openVerifiedRoot(ctx)
		if err != nil {
			res.revoked = errors.Is(err, graph.ErrRevoked)
			res.walkErr = err
			return res
		}
		root = opened
		defer func() { _ = root.Close() }()
	}
	selectedPython := selected != "" && path.Ext(selected) == ".py"
	res.walkErr = v.walkSources(ctx, func(e sourcecatalog.Entry) sourcecatalog.WalkStep {
		ancestorInit := selectedPython && path.Base(e.Path) == "__init__.py" && strings.HasPrefix(selected, path.Dir(e.Path)+"/")
		if selected != "" && e.Path != selected && !ancestorInit && (!e.IsDir || !strings.HasPrefix(selected, e.Path+"/")) {
			return sourcecatalog.WalkSkip
		}
		if selected == "" {
			switch e.Path {
			case "go.work":
				res.manifests.goWork = true
				res.moduleBlocked = true
			case "vendor":
				res.manifests.vendor = true
				res.moduleBlocked = true
			}
		}
		if e.Path == "go.mod" && moduleDraft.Absent {
			res.moduleBlocked = true
		}
		if e.IsSymlink || !v.admitsEntry(e.Path, e.IsDir) {
			return sourcecatalog.WalkSkip
		}
		if e.IsDir {
			return sourcecatalog.WalkContinue
		}
		if !fs.FileMode(e.Mode).IsRegular() {
			return sourcecatalog.WalkSkip
		}
		if path.Base(e.Path) == "__init__.py" {
			if dir := path.Dir(e.Path); dir != "." {
				res.markers[dir] = graph.PackageMarkerPresent
			}
			if selected != "" && e.Path != selected {
				return sourcecatalog.WalkContinue
			}
		}
		if selected == "" && e.Path == "go.mod" {
			res.manifests.goMod = true
			res.pinModule = e.Size <= moduleLimit
			return sourcecatalog.WalkContinue
		}
		if !databaseLanguage(e.Path) {
			return sourcecatalog.WalkContinue
		}
		if len(res.files) >= graph.MaxFiles {
			res.partial = true
			res.maxFilesHit = true
			return sourcecatalog.WalkStop
		}
		draft := drafts[e.Path]
		delete(drafts, e.Path)
		if e.Size > graph.MaxFileBytes && draft.ID == "" {
			source, isNew, pinErr := v.pinOversized(ctx, e.Path, e.Size, res.added)
			if pinErr != nil {
				if errors.Is(pinErr, graph.ErrRevoked) {
					res.revoked = true
					return sourcecatalog.WalkStop
				}
				res.partial = true
				return sourcecatalog.WalkContinue
			}
			if isNew {
				res.added[e.Path] = source
			}
			res.files = append(res.files, source.file)
			return sourcecatalog.WalkContinue
		}
		source, isNew, pinErr := v.pin(ctx, root, e.Path, draft, res.added)
		if pinErr != nil {
			if errors.Is(pinErr, graph.ErrRevoked) || errors.Is(pinErr, fs.ErrNotExist) {
				res.revoked = true
				return sourcecatalog.WalkStop
			}
			res.partial = true
			return sourcecatalog.WalkContinue
		}
		if isNew {
			res.added[e.Path] = source
		}
		res.files = append(res.files, source.file)
		return sourcecatalog.WalkContinue
	})
	if res.revoked {
		return res
	}
	if selectedPython {
		for dir := path.Dir(selected); dir != "." && dir != "/"; dir = path.Dir(dir) {
			if res.markers[dir] == graph.PackageMarkerPresent {
				continue
			}
			marker := dir + "/__init__.py"
			switch {
			case v.Scope.Filter != nil && !v.Scope.Filter(marker, false):
				res.markers[dir] = graph.PackageMarkerUnknown
			case v.draftsAtPin[marker].ID != "":
				res.markers[dir] = graph.PackageMarkerPresent
			case res.walkErr == nil:
				res.markers[dir] = graph.PackageMarkerAbsent
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(drafts)) {
		state := drafts[name]
		if path.Base(name) == "__init__.py" && state.ID != "" {
			if dir := path.Dir(name); dir != "." {
				res.markers[dir] = graph.PackageMarkerPresent
			}
		}
		if !state.Absent || len(res.files) >= graph.MaxFiles {
			res.partial = true
			continue
		}
		source, isNew, pinErr := v.pin(ctx, nil, name, state, res.added)
		if pinErr != nil {
			if errors.Is(pinErr, graph.ErrRevoked) {
				res.revoked = true
				break
			}
			res.partial = true
			continue
		}
		if isNew {
			res.added[name] = source
		}
		res.files = append(res.files, source.file)
	}
	return res
}

func (v *DatabaseView) pin(ctx context.Context, root *os.Root, name string, state tools.EditorDocumentState, added map[string]databaseCapture) (databaseCapture, bool, error) {
	if item, ok := v.files[name]; ok {
		return item, false, nil
	}
	if item, ok := added[name]; ok {
		return item, false, nil
	}
	if v.provedAbsent(name) {
		return databaseCapture{}, false, graph.ErrRevoked
	}
	if v.Digests != nil && root != nil && state.ID == "" {
		if reused, ok, err := v.reuseCachedDigest(ctx, root, name); err != nil {
			return databaseCapture{}, false, err
		} else if ok {
			return reused, true, nil
		}
	}
	source, err := v.capture(ctx, name, state)
	if err != nil {
		return databaseCapture{}, false, err
	}
	// Keep only the file's identity during listing; release its text at once
	// so text memory never exceeds one file at a time.
	if source.close != nil {
		source.close()
		source.close = nil
	}
	source.text = ""
	if v.Digests != nil && state.ID == "" {
		v.recordCachedDigest(ctx, name, source)
	}
	release := func() {}
	if v.Memory != nil {
		var memErr error
		release, memErr = v.Memory.ReserveProgramState(ctx, databaseIdentityBytes(source.file))
		if memErr != nil {
			return databaseCapture{}, false, classifyViewError(ctx, memErr)
		}
	}
	source.close = release
	return source, true, nil
}

func (v *DatabaseView) pinOversized(ctx context.Context, name string, size int64, added map[string]databaseCapture) (databaseCapture, bool, error) {
	if item, ok := v.files[name]; ok {
		return item, false, nil
	}
	if item, ok := added[name]; ok {
		return item, false, nil
	}
	if v.provedAbsent(name) {
		return databaseCapture{}, false, graph.ErrRevoked
	}
	file := graph.File{Path: name, Lang: filekind.LanguageForPath(name), Size: size}
	release := func() {}
	if v.Memory != nil {
		var memErr error
		release, memErr = v.Memory.ReserveProgramState(ctx, databaseIdentityBytes(file))
		if memErr != nil {
			return databaseCapture{}, false, classifyViewError(ctx, memErr)
		}
	}
	return databaseCapture{file: file, close: release}, true, nil
}

// PythonPackageMarker reports whether dir contains an admitted __init__.py
// marker without reading marker file contents.
func (v *DatabaseView) PythonPackageMarker(ctx context.Context, dir string) (graph.PackageMarker, error) {
	if err := ctx.Err(); err != nil {
		return graph.PackageMarkerUnknown, err
	}
	if !fs.ValidPath(dir) || dir == "." || strings.ContainsAny(dir, "\\\x00") {
		return graph.PackageMarkerUnknown, graph.ErrRevoked
	}
	v.ensureScope()
	if v.markers == nil {
		v.markers = map[string]graph.PackageMarker{}
	}
	marker := dir + "/__init__.py"
	if v.Scope.Filter != nil && !v.Scope.Filter(marker, false) {
		v.markers[dir] = graph.PackageMarkerUnknown
		return graph.PackageMarkerUnknown, nil
	}
	if draft, ok := v.draftsAtPin[marker]; ok && draft.ID != "" {
		v.markers[dir] = graph.PackageMarkerPresent
		return graph.PackageMarkerPresent, nil
	}
	if state, ok := v.markers[dir]; ok {
		return state, nil
	}
	if v.loaded && v.walkComplete {
		v.markers[dir] = graph.PackageMarkerAbsent
		return graph.PackageMarkerAbsent, nil
	}
	return v.probePackageMarker(ctx, dir)
}

func (v *DatabaseView) probePackageMarker(ctx context.Context, dir string) (graph.PackageMarker, error) {
	marker := dir + "/__init__.py"
	if !v.admitsPath(marker) {
		v.markers[dir] = graph.PackageMarkerAbsent
		return graph.PackageMarkerAbsent, nil
	}
	var root *os.Root
	var err error
	if v.rootIdentity != nil {
		root, err = v.openVerifiedRoot(ctx)
		if errors.Is(err, graph.ErrRevoked) {
			return graph.PackageMarkerUnknown, err
		}
	} else {
		root, err = os.OpenRoot(v.Root.Path)
	}
	if err != nil {
		return graph.PackageMarkerUnknown, nil
	}
	defer func() { _ = root.Close() }()
	present, err := lookupRegularFile(ctx, root, marker)
	if err != nil {
		if ctx.Err() != nil {
			return graph.PackageMarkerUnknown, ctx.Err()
		}
		return graph.PackageMarkerUnknown, nil
	}
	if !present {
		v.markers[dir] = graph.PackageMarkerAbsent
		return graph.PackageMarkerAbsent, nil
	}
	v.markers[dir] = graph.PackageMarkerPresent
	return graph.PackageMarkerPresent, nil
}

func (v *DatabaseView) ensureScope() {
	if v.ignored == nil {
		v.ignored = sourcescope.New(v.Root.Path, sourcescope.Options{Plane: sourcescope.Plane{IgnoreFiles: true}})
	}
}

func (v *DatabaseView) remember(ctx context.Context, files []graph.File, partial bool) ([]graph.File, error) {
	v.loaded = true
	v.index = files
	if partial || ctx.Err() != nil {
		v.indexErr = graph.ErrInventoryPartial
	}
	return v.inventory(ctx)
}

func (v *DatabaseView) inventory(ctx context.Context) ([]graph.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return slices.Clone(v.index), v.indexErr
}

func (v *DatabaseView) ValidateCapture(ctx context.Context, f graph.File) error {
	s, ok := v.files[f.Path]
	if !ok || s.file != f {
		return graph.ErrRevoked
	}
	return ctx.Err()
}

func (v *DatabaseView) Read(ctx context.Context, f graph.File) ([]byte, error) {
	if err := v.ValidateCapture(ctx, f); err != nil {
		return nil, err
	}
	if f.Size > graph.MaxFileBytes {
		return nil, graph.ErrLimit
	}
	draft := v.draftsAtPin[f.Path]
	fresh, err := v.capture(ctx, f.Path, draft)
	if err != nil {
		var memLimit *toolcontract.ProgramMemoryLimitError
		if errors.Is(err, graph.ErrLimit) && !errors.As(err, &memLimit) {
			return nil, graph.ErrRevoked
		}
		return nil, classifyViewError(ctx, err)
	}
	defer fresh.close()
	if fresh.file != f {
		return nil, graph.ErrRevoked
	}
	return []byte(fresh.text), nil
}

func (v *DatabaseView) Close() {
	for _, s := range v.files {
		if s.close != nil {
			s.close()
		}
	}
	v.module.close()
	v.files = nil
	v.loaded = false
	v.rootIdentity = nil
	v.narrow = nil
	v.draftsAtPin = nil
	v.index = nil
	v.indexErr = nil
	v.ignored = nil
	if v.history != nil {
		v.history.base.Close()
		_ = v.history.tree.Close()
		v.history.release()
		v.history = nil
	}
}
