package survey

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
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
	Capture       func(context.Context, string) (sourceview.InventoryCapture, error)
	// MaxFiles overrides graph.MaxFiles when positive.
	MaxFiles           int
	files              map[string]*databaseCapture
	held               *heldText
	loaded             bool
	narrow             map[string]error
	prefixes           map[string]prefixListing
	draftsAtPin        map[string]tools.EditorDocumentState
	blockedAtPin       bool
	epoch              repochange.Epoch
	catalogProven      bool
	settled            bool
	settleWatch        func(context.Context, string, time.Duration) repochange.SettleStatus
	rootIdentity       fs.FileInfo
	beforeRootAcquire  func()
	beforeNegativeStep func(step int, part string)
	onScanAttempt      func(attempt int, phase string)
	history            *historyView
	index              []graph.File
	indexErr           error
	ignored            *sourcescope.Scope
}

type prefixListing struct {
	files []graph.File
	err   error
}

type scanSelection struct {
	exact  map[string]bool // true for a selected path, false for a directory above one
	prefix string
}

func selectPaths(names []string) scanSelection {
	exact := make(map[string]bool, len(names))
	for _, name := range names {
		exact[name] = true
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if _, seen := exact[dir]; seen {
				break
			}
			exact[dir] = false
		}
	}
	return scanSelection{exact: exact}
}

func (s scanSelection) full() bool { return len(s.exact) == 0 && s.prefix == "" }

func (s scanSelection) acceptsEntry(e sourcecatalog.Entry) bool {
	if len(s.exact) != 0 {
		named, onPath := s.exact[e.Path]
		return onPath && (named || e.IsDir)
	}
	if s.prefix != "" {
		if e.IsDir {
			return dirMatchesPrefix(e.Path, s.prefix)
		}
		return relation.MatchesPrefix(e.Path, s.prefix)
	}
	return true
}

func (s scanSelection) drafts(all map[string]tools.EditorDocumentState) map[string]tools.EditorDocumentState {
	if s.full() {
		return maps.Clone(all)
	}
	out := map[string]tools.EditorDocumentState{}
	if len(s.exact) != 0 {
		for name, selected := range s.exact {
			if state, ok := all[name]; ok && selected {
				out[name] = state
			}
		}
		return out
	}
	for name, state := range all {
		if relation.MatchesPrefix(name, s.prefix) {
			out[name] = state
		}
	}
	return out
}

func dirMatchesPrefix(dir, prefix string) bool {
	dirSlash := dir + "/"
	if len(prefix) <= len(dirSlash) {
		return relation.MatchesPrefix(dirSlash, prefix)
	}
	return relation.MatchesPrefix(prefix, dirSlash)
}

func asciiLower(s string) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			if b.Len() == 0 {
				b.Grow(len(s))
				b.WriteString(s[:i])
			}
			b.WriteByte(c + ('a' - 'A'))
		} else if b.Len() > 0 {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return s
	}
	return b.String()
}

func (v *DatabaseView) fileCap() int {
	if v.MaxFiles > 0 {
		return v.MaxFiles
	}
	return graph.MaxFiles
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
	return v.scan(ctx, scanSelection{})
}

// FilesAt receives planner-proven paths, never a glob. Prune siblings before
// capture and retain the same draft revisions for later statements.
func (v *DatabaseView) FilesAt(ctx context.Context, names ...string) ([]graph.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var unseen []string
	for _, name := range names {
		if name == "." || !fs.ValidPath(name) {
			return nil, graph.ErrRevoked
		}
		_, looked := v.narrow[name]
		_, pinned := v.files[name]
		if !looked && !pinned && (!v.loaded || v.indexErr != nil) {
			unseen = append(unseen, name)
		}
	}
	if len(unseen) != 0 {
		if _, err := v.scan(ctx, selectPaths(unseen)); err != nil && !errors.Is(err, graph.ErrInventoryPartial) {
			return nil, err
		}
	}
	var files []graph.File
	var partial error
	for _, name := range names {
		if item, ok := v.files[name]; ok {
			files = append(files, item.file)
		}
		if err := v.narrow[name]; err != nil {
			partial = err
		}
	}
	return files, partial
}

// FilesUnder lists admitted files matching an ASCII case-insensitive path
// prefix, pruning directories that cannot hold a match, up to the file cap.
func (v *DatabaseView) FilesUnder(ctx context.Context, prefix string) ([]graph.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if prefix == "" {
		return v.Files(ctx)
	}
	key := asciiLower(prefix)
	if cached, ok := v.prefixes[key]; ok {
		return slices.Clone(cached.files), cached.err
	}
	if v.loaded && v.indexErr == nil {
		var matched []graph.File
		for _, f := range v.index {
			if relation.MatchesPrefix(f.Path, prefix) {
				matched = append(matched, f)
			}
		}
		return matched, nil
	}
	return v.scan(ctx, scanSelection{prefix: prefix})
}

func (v *DatabaseView) scan(ctx context.Context, sel scanSelection) ([]graph.File, error) {
	initialScan := v.files == nil
	for attempt := range 2 {
		if v.onScanAttempt != nil {
			v.onScanAttempt(attempt, "start")
		}
		files, retry, err := v.scanOnce(ctx, sel, initialScan && attempt == 0)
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
	h := v.heldText()
	h.drop(v.files)
	v.module.close(h)
	v.files = nil
	v.loaded = false
	v.catalogProven = false
	v.settled = false
	v.rootIdentity = nil
	v.narrow = nil
	v.prefixes = nil
	v.draftsAtPin = nil
	v.index = nil
	v.indexErr = nil
}

func (v *DatabaseView) scanOnce(ctx context.Context, sel scanSelection, allowDelayedEpochRetry bool) ([]graph.File, bool, error) {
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
		v.files = map[string]*databaseCapture{}
		v.narrow = map[string]error{}
		v.prefixes = map[string]prefixListing{}
		v.draftsAtPin = drafts
		v.blockedAtPin = blocked
		v.module.blocked = blocked
	} else if err := v.prepareContinuation(ctx); err != nil {
		return nil, false, err
	}
	drafts := sel.drafts(v.draftsAtPin)
	moduleDraft := drafts["go.mod"]
	delete(drafts, "go.mod")
	res := v.collectScan(ctx, sel, drafts, moduleDraft)
	if res.revoked {
		res.closeAdded(v.heldText())
		return nil, false, graph.ErrRevoked
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		res.closeAdded(v.heldText())
		return nil, false, ctxErr
	}
	if !repochange.EpochCurrent(v.Root.Path, v.epoch) {
		res.closeAdded(v.heldText())
		if allowDelayedEpochRetry && !v.catalogProven {
			return nil, true, nil
		}
		return nil, false, graph.ErrRevoked
	}
	if !initial && !v.catalogProven {
		if verifyErr := v.verifyContinuation(ctx); verifyErr != nil {
			res.closeAdded(v.heldText())
			return nil, false, verifyErr
		}
	}
	maps.Copy(v.files, res.added)
	v.module.blocked = res.moduleBlocked
	if sel.full() && res.pinModule && !res.partial && res.walkErr == nil {
		for _, file := range res.files {
			if file.Lang == "go" && !strings.Contains(file.Path, "/") {
				v.module.capture(ctx, v, moduleDraft)
				break
			}
		}
	}
	out, outErr := v.finishScan(ctx, sel, res.files, res.walkErr != nil || res.partial)
	return out, false, outErr
}

func (v *DatabaseView) finishScan(ctx context.Context, sel scanSelection, files []graph.File, partial bool) ([]graph.File, error) {
	var listErr error
	if partial {
		listErr = graph.ErrInventoryPartial
	}
	if len(sel.exact) != 0 {
		for name, selected := range sel.exact {
			if selected {
				v.narrow[name] = listErr
			}
		}
		return files, listErr
	}
	if sel.prefix != "" {
		v.prefixes[asciiLower(sel.prefix)] = prefixListing{files: files, err: listErr}
		return slices.Clone(files), listErr
	}
	return v.remember(ctx, files, partial)
}

type scanCollection struct {
	files         []graph.File
	added         map[string]*databaseCapture
	pinModule     bool
	moduleBlocked bool
	partial       bool
	revoked       bool
	walkErr       error
}

func (c *scanCollection) closeAdded(h *heldText) { h.drop(c.added) }

// admitEntry decides whether a walked entry is a source file this view can
// list, and otherwise how the walk continues. The walk visits parents before
// children and prunes the whole subtree on WalkSkip, so each component is
// checked once. Drafts bypass the walk and check their full chain.
func (v *DatabaseView) admitEntry(e sourcecatalog.Entry) (bool, sourcecatalog.WalkStep) {
	if e.IsSymlink || !fs.ValidPath(e.Path) || strings.Contains(e.Path, "\\") || strings.HasPrefix(e.Name, ".") || v.Scope.Filter != nil && !v.Scope.Filter(e.Path, e.IsDir) {
		return false, sourcecatalog.WalkSkip
	}
	if e.IsDir {
		if _, prune := v.ignored.PruneDir(e.Path, ""); prune {
			return false, sourcecatalog.WalkSkip
		}
		return false, sourcecatalog.WalkContinue
	}
	if !v.ignored.AdmitFile(e.Path, "") || !fs.FileMode(e.Mode).IsRegular() {
		return false, sourcecatalog.WalkSkip
	}
	return databaseLanguage(e.Path), sourcecatalog.WalkContinue
}

func (v *DatabaseView) collectScan(ctx context.Context, sel scanSelection, drafts map[string]tools.EditorDocumentState, moduleDraft tools.EditorDocumentState) scanCollection {
	res := scanCollection{
		added:         map[string]*databaseCapture{},
		pinModule:     moduleDraft.Absent,
		moduleBlocked: v.module.blocked,
	}
	capFiles := v.fileCap()
	res.walkErr = v.walkSources(ctx, func(e sourcecatalog.Entry) sourcecatalog.WalkStep {
		if !sel.acceptsEntry(e) {
			return sourcecatalog.WalkSkip
		}
		if sel.full() && (e.Path == "go.work" || e.Path == "vendor") {
			res.moduleBlocked = true
		}
		if e.Path == "go.mod" && moduleDraft.Absent {
			res.moduleBlocked = true
		}
		source, step := v.admitEntry(e)
		if step == sourcecatalog.WalkContinue && !e.IsDir && sel.full() && e.Path == "go.mod" {
			res.pinModule = e.Size <= moduleLimit
			return step
		}
		if !source {
			return step
		}
		if len(res.files) >= capFiles {
			res.partial = true
			return sourcecatalog.WalkStop
		}
		delete(drafts, e.Path)
		item, isNew, err := v.pin(ctx, e.Path)
		if err != nil {
			if errors.Is(err, graph.ErrRevoked) {
				res.revoked = true
				return sourcecatalog.WalkStop
			}
			res.partial = true
			return sourcecatalog.WalkContinue
		}
		if isNew {
			res.added[e.Path] = item
		}
		res.files = append(res.files, item.file)
		return sourcecatalog.WalkContinue
	})
	if res.revoked {
		return res
	}
	for _, name := range slices.Sorted(maps.Keys(drafts)) {
		state := drafts[name]
		if !state.Absent || len(res.files) >= capFiles {
			res.partial = true
			continue
		}
		source, isNew, err := v.pin(ctx, name)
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

func (v *DatabaseView) pin(ctx context.Context, name string) (*databaseCapture, bool, error) {
	if item, ok := v.files[name]; ok {
		return item, false, nil
	}
	if _, missing := v.narrow[name]; missing {
		return nil, false, graph.ErrRevoked
	}
	source, err := v.captureHeld(ctx, name)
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

var (
	_ graph.PathInventory   = (*DatabaseView)(nil)
	_ graph.PrefixInventory = (*DatabaseView)(nil)
	_ graph.HeaderView      = (*DatabaseView)(nil)
)

func (v *DatabaseView) Read(ctx context.Context, f graph.File) ([]byte, error) {
	if err := v.ValidateCapture(ctx, f); err != nil {
		return nil, err
	}
	s := v.files[f.Path]
	if s.oversized || s.file.Size > graph.MaxFileBytes {
		return nil, graph.ErrOversized
	}
	text, _, err := v.load(ctx, s)
	if err != nil {
		return nil, err
	}
	return []byte(text), nil
}

func (v *DatabaseView) Header(ctx context.Context, f graph.File) ([]byte, error) {
	if err := v.ValidateCapture(ctx, f); err != nil {
		return nil, err
	}
	s := v.files[f.Path]
	text, header, err := v.load(ctx, s)
	if err != nil {
		return nil, err
	}
	if s.oversized {
		return slices.Clone(header), nil
	}
	return []byte(text[:min(len(text), graph.MaxHeaderBytes)]), nil
}

func (v *DatabaseView) load(ctx context.Context, item *databaseCapture) (string, []byte, error) {
	return v.heldText().load(ctx, item, func() (*databaseCapture, error) { return v.captureLocked(ctx, item.file.Path) })
}

func (v *DatabaseView) Close() {
	v.resetScan()
	v.ignored = nil
	if v.history != nil {
		v.history.close()
	}
}
