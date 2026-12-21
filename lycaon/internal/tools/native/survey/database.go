package survey

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"time"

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
	module             moduleRequest
	IdentityValue      graph.Identity
	Root               projectroot.RootRef
	Tools              tools.ToolContext
	Catalog            *sourcecatalog.Catalog
	Scope              sandbox.CompiledReadScope
	Boundary           *sandbox.Boundary
	Memory             *toolcontract.ProgramMemory
	Capture            func(context.Context, string) (string, func(), error)
	files              map[string]databaseCapture
	loaded             bool
	narrow             map[string]error
	draftsAtPin        map[string]tools.EditorDocumentState
	blockedAtPin       bool
	epoch              repochange.Epoch
	catalogProven      bool
	settled            bool
	settleWatch        func(context.Context, string, time.Duration) repochange.SettleStatus
	rootDev            uint64
	rootIno            uint64
	rootPinned         bool
	beforeRootAcquire  func()
	beforeNegativeStep func(step int, part string)
	onScanAttempt      func(attempt int, phase string)
	history            *historyView
	index              []graph.File
	indexErr           error
	ignored            *sourcescope.Scope
}

func (v *DatabaseView) Identity() graph.Identity { return v.IdentityValue }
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
		if v.onScanAttempt != nil {
			v.onScanAttempt(attempt, "start")
		}
		files, retry, err := v.scanOnce(ctx, selected, initialScan && attempt == 0)
		if !retry {
			if err == nil && v.onScanAttempt != nil {
				v.onScanAttempt(attempt, "commit")
			}
			return files, err
		}
		if v.onScanAttempt != nil {
			v.onScanAttempt(attempt, "discard")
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
	v.catalogProven = false
	v.settled = false
	v.rootPinned = false
	v.rootDev = 0
	v.rootIno = 0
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
	initial := v.files == nil
	if initial {
		if err := v.pinRootIdentity(); err != nil {
			return nil, false, err
		}
		v.catalogProven = v.settleCatalog(ctx)
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		v.epoch = repochange.CurrentEpoch(v.Root.Path)
		drafts, blocked, err := v.drafts(ctx)
		if err != nil {
			return nil, false, graph.ErrRevoked
		}
		v.files = map[string]databaseCapture{}
		v.narrow = map[string]error{}
		v.draftsAtPin = drafts
		v.blockedAtPin = blocked
		v.module.blocked = blocked
	} else if err := v.prepareContinuation(ctx); err != nil {
		return nil, false, err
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
	if res.revoked {
		res.closeAdded()
		return nil, false, graph.ErrRevoked
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		res.closeAdded()
		return nil, false, ctxErr
	}
	if !repochange.EpochCurrent(v.Root.Path, v.epoch) {
		res.closeAdded()
		if allowDelayedEpochRetry && !v.catalogProven {
			return nil, true, nil
		}
		return nil, false, graph.ErrRevoked
	}
	if !initial && !v.catalogProven {
		if verifyErr := v.verifyContinuation(ctx); verifyErr != nil {
			res.closeAdded()
			return nil, false, verifyErr
		}
	}
	maps.Copy(v.files, res.added)
	v.module.blocked = res.moduleBlocked
	if selected == "" && res.pinModule && !res.partial && res.walkErr == nil {
		for _, file := range res.files {
			if file.Lang == "go" && !strings.Contains(file.Path, "/") {
				v.module.capture(ctx, v, moduleDraft)
				break
			}
		}
	}
	if selected != "" {
		if res.walkErr != nil || res.partial {
			v.narrow[selected] = graph.ErrInventoryPartial
		} else {
			v.narrow[selected] = nil
		}
		return res.files, false, v.narrow[selected]
	}
	remembered, remErr := v.remember(ctx, res.files, res.walkErr != nil || res.partial)
	return remembered, false, remErr
}

type scanCollection struct {
	files         []graph.File
	added         map[string]databaseCapture
	pinModule     bool
	moduleBlocked bool
	partial       bool
	revoked       bool
	walkErr       error
}

func (c *scanCollection) closeAdded() {
	for _, s := range c.added {
		s.close()
	}
}

func (v *DatabaseView) collectScan(ctx context.Context, selected string, drafts map[string]tools.EditorDocumentState, moduleDraft tools.EditorDocumentState) scanCollection {
	res := scanCollection{
		added:         map[string]databaseCapture{},
		pinModule:     moduleDraft.Absent,
		moduleBlocked: v.module.blocked,
	}
	res.walkErr = v.walkSources(ctx, func(e sourcecatalog.Entry) sourcecatalog.WalkStep {
		if selected != "" && e.Path != selected && (!e.IsDir || !strings.HasPrefix(selected, e.Path+"/")) {
			return sourcecatalog.WalkSkip
		}
		if selected == "" && (e.Path == "go.work" || e.Path == "vendor") {
			res.moduleBlocked = true
		}
		if e.Path == "go.mod" && moduleDraft.Absent {
			res.moduleBlocked = true
		}
		// The catalog walk visits parents before children and prunes the
		// whole subtree on WalkSkip. Check each component once. Drafts,
		// which can bypass that traversal, still check their full chain.
		if e.IsSymlink || !fs.ValidPath(e.Path) || strings.Contains(e.Path, "\\") || strings.HasPrefix(e.Name, ".") || v.Scope.Filter != nil && !v.Scope.Filter(e.Path, e.IsDir) {
			return sourcecatalog.WalkSkip
		}
		if e.IsDir {
			if _, prune := v.ignored.PruneDir(e.Path, ""); prune {
				return sourcecatalog.WalkSkip
			}
			return sourcecatalog.WalkContinue
		}
		if !v.ignored.AdmitFile(e.Path, "") || !fs.FileMode(e.Mode).IsRegular() {
			return sourcecatalog.WalkSkip
		}
		if selected == "" && e.Path == "go.mod" {
			res.pinModule = e.Size <= moduleLimit
			return sourcecatalog.WalkContinue
		}
		if !databaseLanguage(e.Path) {
			return sourcecatalog.WalkContinue
		}
		if len(res.files) >= graph.MaxFiles {
			res.partial = true
			return sourcecatalog.WalkStop
		}
		draft := drafts[e.Path]
		delete(drafts, e.Path)
		if e.Size > graph.MaxFileBytes && draft.ID == "" {
			res.partial = true
			return sourcecatalog.WalkContinue
		}
		source, isNew, err := v.pin(ctx, e.Path, draft)
		if err != nil {
			if errors.Is(err, graph.ErrRevoked) {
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
	for _, name := range slices.Sorted(maps.Keys(drafts)) {
		state := drafts[name]
		if !state.Absent || len(res.files) >= graph.MaxFiles {
			res.partial = true
			continue
		}
		source, isNew, err := v.pin(ctx, name, state)
		if err != nil {
			if errors.Is(err, graph.ErrRevoked) {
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

func (v *DatabaseView) pin(ctx context.Context, name string, state tools.EditorDocumentState) (databaseCapture, bool, error) {
	if item, ok := v.files[name]; ok {
		return item, false, nil
	}
	if _, missing := v.narrow[name]; missing {
		return databaseCapture{}, false, graph.ErrRevoked
	}
	source, err := v.capture(ctx, name, state)
	return source, err == nil, err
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
