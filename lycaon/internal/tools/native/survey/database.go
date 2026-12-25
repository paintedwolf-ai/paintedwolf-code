package survey

import (
	"context"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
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
	Capture       func(context.Context, string) (string, func(), error)
	PinnedAt      time.Time
	files         map[string]databaseCapture
	loaded        bool
	narrow        map[string]error
	draftsAtPin   map[string]tools.EditorDocumentState
	blockedAtPin  bool
	epoch         repochange.Epoch
	watched       bool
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
	if err != nil || scope.Key != v.Scope.Key {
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
		if err != nil || blocked != v.blockedAtPin || !maps.Equal(current, v.draftsAtPin) {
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

func (v *DatabaseView) scan(ctx context.Context, selected string) ([]graph.File, error) {
	initialScan := v.files == nil
	for attempt := range 2 {
		files, retry, err := v.scanOnce(ctx, selected, initialScan && attempt == 0)
		if !retry {
			return files, err
		}
		v.resetScan()
	}
	return nil, graph.ErrRevoked
}

func (v *DatabaseView) resetScan() {
	for _, s := range v.files {
		s.close()
	}
	v.module.close()
	v.files = nil
	v.loaded = false
	v.watched = false
	v.narrow = nil
	v.draftsAtPin = nil
	v.index = nil
	v.indexErr = nil
}

func (v *DatabaseView) scanOnce(ctx context.Context, selected string, allowDelayedEpochRetry bool) ([]graph.File, bool, error) {
	// Resolve the profile once per admitted scan. Recheck its scope before
	// the first open. The graph retains the original context for every
	// delivery barrier, including when this scan supplied cached results.
	ctx, err := v.Boundary.WithToolProfileSnapshot(ctx, v.Tools.ProfileID())
	if err != nil {
		return nil, false, graph.ErrRevoked
	}
	if err := v.validateScope(ctx); err != nil {
		return nil, false, err
	}
	v.ensureScope()
	if v.files == nil {
		v.epoch = repochange.CurrentEpoch(v.Root.Path)
		v.watched = repochange.Coverage(v.Root.Path).Complete
		drafts, blocked, err := v.drafts(ctx)
		if err != nil {
			return nil, false, graph.ErrRevoked
		}
		v.files = map[string]databaseCapture{}
		v.narrow = map[string]error{}
		v.draftsAtPin = drafts
		v.blockedAtPin = blocked
		v.module.blocked = blocked
	} else if !v.watched || !repochange.Coverage(v.Root.Path).Complete || !repochange.EpochCurrent(v.Root.Path, v.epoch) {
		// A second materialization needs affirmative continuity. Reusing an
		// already pinned path is safe even when full watch coverage is absent.
		return nil, false, graph.ErrRevoked
	}
	drafts := map[string]tools.EditorDocumentState{}
	if selected == "" {
		drafts = maps.Clone(v.draftsAtPin)
	} else if state, ok := v.draftsAtPin[selected]; ok {
		drafts[selected] = state
	}
	moduleDraft := drafts["go.mod"]
	delete(drafts, "go.mod")
	pinModule := moduleDraft.Absent
	var files []graph.File
	partial := false
	err = v.walkSources(ctx, func(e sourcecatalog.Entry) sourcecatalog.WalkStep {
		if selected != "" && e.Path != selected && (!e.IsDir || !strings.HasPrefix(selected, e.Path+"/")) {
			return sourcecatalog.WalkSkip
		}
		if selected == "" && (e.Path == "go.work" || e.Path == "vendor") {
			v.module.blocked = true
		}
		if e.Path == "go.mod" && moduleDraft.Absent {
			v.module.blocked = true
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
		if selected == "" && e.Path == "go.mod" {
			pinModule = e.Size <= moduleLimit
			return sourcecatalog.WalkContinue
		}
		if !databaseLanguage(e.Path) {
			return sourcecatalog.WalkContinue
		}
		if len(files) >= graph.MaxFiles {
			partial = true
			return sourcecatalog.WalkStop
		}
		draft := drafts[e.Path]
		delete(drafts, e.Path)
		if e.Size > graph.MaxFileBytes && draft.ID == "" {
			partial = true
			return sourcecatalog.WalkContinue
		}
		source, err := v.pin(ctx, e.Path, draft)
		if err != nil {
			partial = true
			return sourcecatalog.WalkContinue
		}
		v.files[e.Path] = source
		files = append(files, source.file)
		return sourcecatalog.WalkContinue
	})
	for _, name := range slices.Sorted(maps.Keys(drafts)) {
		state := drafts[name]
		if !state.Absent || len(files) >= graph.MaxFiles {
			partial = true
			continue
		}
		source, err := v.pin(ctx, name, state)
		if err != nil {
			partial = true
			continue
		}
		v.files[name] = source
		files = append(files, source.file)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if selected == "" && pinModule && !partial && err == nil {
		for _, file := range files {
			if file.Lang == "go" && !strings.Contains(file.Path, "/") {
				v.module.capture(ctx, v, moduleDraft)
				break
			}
		}
	}
	if !repochange.EpochCurrent(v.Root.Path, v.epoch) {
		if allowDelayedEpochRetry && !v.watched {
			return nil, true, nil
		}
		return nil, false, graph.ErrRevoked
	}
	if selected != "" {
		if err != nil || partial {
			v.narrow[selected] = graph.ErrInventoryPartial
		} else {
			v.narrow[selected] = nil
		}
		return files, false, v.narrow[selected]
	}
	remembered, remErr := v.remember(ctx, files, err != nil || partial)
	return remembered, false, remErr
}

func (v *DatabaseView) pin(ctx context.Context, name string, state tools.EditorDocumentState) (databaseCapture, error) {
	if item, ok := v.files[name]; ok {
		return item, nil
	}
	if _, missing := v.narrow[name]; missing {
		return databaseCapture{}, graph.ErrRevoked
	}
	return v.capture(ctx, name, state)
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
	return []byte(v.files[f.Path].text), nil
}

func (v *DatabaseView) Close() {
	v.resetScan()
	v.ignored = nil
	if v.history != nil {
		v.history.base.Close()
		_ = v.history.tree.Close()
		v.history.release()
		v.history = nil
	}
}
