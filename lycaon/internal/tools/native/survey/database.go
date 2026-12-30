package survey

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/projectroot"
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
	IdentityValue graph.Identity
	Root          projectroot.RootRef
	Tools         tools.ToolContext
	Catalog       *sourcecatalog.Catalog
	Scope         sandbox.CompiledReadScope
	Boundary      *sandbox.Boundary
	Memory        *toolcontract.ProgramMemory
	Digests       *workspace.DigestCache
	Capture       func(context.Context, string) (sourceview.InventoryCapture, error)
	// Head reads the start of a file whose name states no language.
	Head func(ctx context.Context, path string, limit int) ([]byte, error)
	// MaxFiles overrides graph.MaxFiles when positive.
	MaxFiles int
	PinnedAt time.Time
	files    map[string]*databaseCapture
	// reads is the filter that the graph lists with.
	reads graph.Reads
	// stored holds the digests of the files that stored facts answered for.
	stored        map[string]string
	held          *heldText
	loaded        bool
	narrow        map[string]error
	prefixes      map[string]prefixListing
	markers       map[string]graph.PackageMarker
	draftsAtPin   map[string]tools.EditorDocumentState
	readingFacts  bool
	pinned        pinnedRoot
	onScanAttempt func(attempt int, phase string)
	history       *historyView
	index         []graph.File
	indexErr      error
	ignored       *sourcescope.Scope
	meta          *graph.SnapshotMeta
}

type prefixListing struct {
	sel   scanSelection
	files []graph.File
	err   error
}

func (v *DatabaseView) fileCap() int {
	if v.MaxFiles > 0 {
		return v.MaxFiles
	}
	return graph.MaxFiles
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
	if v.stored != nil {
		return v.confirmFacts(ctx)
	}
	// Revalidate at the graph's delivery barriers, never once per file.
	// A new draft must invalidate a previously disk-only pin as well.
	if v.draftsAtPin != nil {
		current, err := v.drafts(ctx)
		if err != nil || !maps.Equal(current, v.draftsAtPin) {
			return graph.ErrRevoked
		}
	}
	return ctx.Err()
}

func (v *DatabaseView) Files(ctx context.Context, reads graph.Reads) ([]graph.File, error) {
	v.reads = reads
	if v.loaded {
		return v.inventory(ctx)
	}
	return v.scan(ctx, scanSelection{})
}

// FilesAt receives planner-proven paths, never a glob. Prune siblings before
// capture and retain the same draft revisions for later statements. A file it
// names is returned even if a listing leaves it out, and without a language
// when it has none. One that cannot be read makes the answer partial.
func (v *DatabaseView) FilesAt(ctx context.Context, reads graph.Reads, names ...string) ([]graph.File, error) {
	v.reads = reads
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
		if !looked && !pinned {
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

// Lists reports whether the ordinary listing has a file at the path, if it
// exists.
func (v *DatabaseView) Lists(name string) bool {
	v.ensureScope()
	return v.admitsPath(scanSelection{}, name)
}

// FilesUnder lists files matching an ASCII case-insensitive path prefix,
// pruning directories that cannot hold a match, up to the file cap. It treats
// what the prefix spells out as FilesAt does.
func (v *DatabaseView) FilesUnder(ctx context.Context, reads graph.Reads, prefix string) ([]graph.File, error) {
	v.reads = reads
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if prefix == "" {
		return v.Files(ctx, reads)
	}
	v.ensureScope()
	sel := v.resolve(scanSelection{prefix: prefix})
	key := sel.key()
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
		if v.answeredByIndex(sel, matched) {
			return matched, nil
		}
	}
	return v.scan(ctx, sel)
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
	v.files = nil
	v.stored = nil
	v.loaded = false
	v.pinned.forget()
	v.narrow = nil
	v.prefixes = nil
	v.markers = nil
	v.draftsAtPin = nil
	v.index = nil
	v.indexErr = nil
}

func (v *DatabaseView) scanOnce(ctx context.Context, sel scanSelection, again bool) ([]graph.File, bool, error) {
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
	if err := v.pinGeneration(ctx); err != nil {
		return nil, false, err
	}
	sel = v.resolve(sel)
	drafts := v.selectDrafts(sel)
	res := v.collectScan(ctx, sel, drafts)
	if res.revoked {
		res.closeAdded(v.heldText())
		return nil, false, graph.ErrRevoked
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		res.closeAdded(v.heldText())
		return nil, false, ctxErr
	}
	var pending []scanSelection
	if len(sel.exact) == 0 && !res.partial && res.walkErr == nil {
		pending = append(pending, sel)
	}
	if err := v.verifyRead(ctx, res.added, pending...); err != nil {
		res.closeAdded(v.heldText())
		if again && errors.Is(err, graph.ErrRevoked) {
			return nil, true, nil
		}
		return nil, false, err
	}
	maps.Copy(v.files, res.added)
	out, outErr := v.finishScan(ctx, sel, res.files, res.walkErr != nil || res.partial)
	return out, false, outErr
}

// pinGeneration fixes the root and its unsaved documents for the
// first statement, and checks them for each later one.
func (v *DatabaseView) pinGeneration(ctx context.Context) error {
	if v.files != nil {
		return v.verifyRead(ctx, nil)
	}
	if err := v.pinned.pin(v.Root.Path); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	drafts, err := v.drafts(ctx)
	if err != nil {
		return graph.ErrRevoked
	}
	v.files = map[string]*databaseCapture{}
	v.narrow = map[string]error{}
	v.prefixes = map[string]prefixListing{}
	v.markers = map[string]graph.PackageMarker{}
	v.draftsAtPin = drafts
	return nil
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
	marker := dir + "/__init__.py"
	if v.Scope.Filter != nil && !v.Scope.Filter(marker, false) {
		return graph.PackageMarkerUnknown, nil
	}
	if draft, ok := v.draftsAtPin[marker]; ok && draft.ID != "" {
		return graph.PackageMarkerPresent, nil
	}
	if cap, ok := v.files[marker]; ok {
		if cap != nil {
			return graph.PackageMarkerPresent, nil
		}
		return graph.PackageMarkerAbsent, nil
	}
	if state, ok := v.markers[dir]; ok {
		return state, nil
	}
	if !v.admitsPath(scanSelection{}, marker) {
		return graph.PackageMarkerAbsent, nil
	}
	root, err := v.pinned.open()
	if err != nil {
		if errors.Is(err, graph.ErrRevoked) {
			return graph.PackageMarkerUnknown, err
		}
		return graph.PackageMarkerUnknown, nil
	}
	defer func() { _ = root.Close() }()
	state := v.probeMarker(root, dir)
	if v.markers != nil {
		v.markers[dir] = state
	}
	return state, nil
}

// probeMarker checks for an exact-case regular __init__.py entry inside dir so
// case-insensitive filesystems do not treat __INIT__.py as a package marker.
func (v *DatabaseView) probeMarker(root *os.Root, dir string) graph.PackageMarker {
	f, err := root.Open(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return graph.PackageMarkerAbsent
		}
		return graph.PackageMarkerUnknown
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return graph.PackageMarkerUnknown
	}
	for _, entry := range entries {
		if entry.Name() != "__init__.py" {
			continue
		}
		if entry.Type().IsRegular() {
			return graph.PackageMarkerPresent
		}
		return graph.PackageMarkerAbsent
	}
	return graph.PackageMarkerAbsent
}

func (v *DatabaseView) recordAncestorMarkers(root *os.Root, rel string) {
	if v.markers == nil {
		return
	}
	for dir := rel; ; {
		slash := strings.LastIndexByte(dir, '/')
		if slash <= 0 {
			return
		}
		dir = dir[:slash]
		if _, seen := v.markers[dir]; seen {
			continue
		}
		marker := dir + "/__init__.py"
		if v.Scope.Filter != nil && !v.Scope.Filter(marker, false) {
			v.markers[dir] = graph.PackageMarkerUnknown
			continue
		}
		if draft, ok := v.draftsAtPin[marker]; ok && draft.ID != "" {
			v.markers[dir] = graph.PackageMarkerPresent
			continue
		}
		if !v.admitsPath(scanSelection{}, marker) {
			v.markers[dir] = graph.PackageMarkerAbsent
			continue
		}
		v.markers[dir] = v.probeMarker(root, dir)
	}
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
		v.prefixes[sel.key()] = prefixListing{sel: sel, files: files, err: listErr}
		return slices.Clone(files), listErr
	}
	return v.remember(ctx, files, partial)
}

type scanCollection struct {
	files   []graph.File
	added   map[string]*databaseCapture
	partial bool
	revoked bool
	walkErr error
}

func (c *scanCollection) closeAdded(h *heldText) { h.drop(c.added) }

func (v *DatabaseView) collectScan(ctx context.Context, sel scanSelection, drafts map[string]tools.EditorDocumentState) scanCollection {
	res := scanCollection{added: map[string]*databaseCapture{}, partial: sel.refused}
	root, err := v.pinned.open()
	if err != nil {
		res.revoked = true
		return res
	}
	defer func() { _ = root.Close() }()
	capFiles := v.fileCap()
	res.walkErr = v.walkSources(ctx, func(e sourcecatalog.Entry) sourcecatalog.WalkStep {
		if !sel.acceptsEntry(e) {
			return sourcecatalog.WalkSkip
		}
		if step := v.admitEntry(sel, e); step != sourcecatalog.WalkContinue || e.IsDir {
			res.partial = res.partial || step != sourcecatalog.WalkContinue && sel.spells(e.Path)
			return step
		}
		delete(drafts, e.Path)
		if taken := v.collectTaken(ctx, sel, e.Path, &res); !taken {
			if res.revoked {
				return sourcecatalog.WalkStop
			}
			return sourcecatalog.WalkContinue
		}
		if len(res.files) >= capFiles {
			res.partial = true
			return sourcecatalog.WalkStop
		}
		item, isNew, err := v.pin(ctx, root, e.Path)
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
		if len(sel.exact) != 0 && item.file.Lang == "python" {
			v.recordAncestorMarkers(root, e.Path)
		}
		res.files = append(res.files, item.file)
		return sourcecatalog.WalkContinue
	})
	if res.revoked {
		return res
	}
	for _, name := range slices.Sorted(maps.Keys(drafts)) {
		if !v.collectTaken(ctx, sel, name, &res) {
			if res.revoked {
				break
			}
			continue
		}
		state := drafts[name]
		if !state.Absent || len(res.files) >= capFiles {
			res.partial = true
			continue
		}
		source, isNew, err := v.pin(ctx, root, name)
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

func (v *DatabaseView) collectTaken(ctx context.Context, sel scanSelection, name string, res *scanCollection) bool {
	taken, err := v.takes(ctx, sel, name)
	res.revoked = res.revoked || errors.Is(err, graph.ErrRevoked)
	res.partial = res.partial || err != nil
	return taken && err == nil
}

func (v *DatabaseView) pin(ctx context.Context, root *os.Root, name string) (*databaseCapture, bool, error) {
	if item, ok := v.files[name]; ok {
		return item, false, nil
	}
	if _, missing := v.narrow[name]; missing {
		return nil, false, graph.ErrRevoked
	}
	source, err := v.pinContent(ctx, root, name)
	if digest, answered := v.stored[name]; err == nil && answered && digest != "" && digest != source.file.Digest {
		v.heldText().drop(map[string]*databaseCapture{name: source})
		return nil, false, graph.ErrRevoked
	}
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
	if _, draft := v.draftsAtPin[item.file.Path]; !draft && item.close != nil {
		root, err := v.pinned.open()
		if err != nil {
			return "", nil, err
		}
		defer func() { _ = root.Close() }()
		if err := v.verifyPinned(ctx, root, item.file.Path, item); err != nil {
			return "", nil, err
		}
	}
	return v.heldText().load(ctx, item, func() (*databaseCapture, error) { return v.captureLocked(ctx, item.file.Path) })
}

func (v *DatabaseView) Close() {
	v.resetScan()
	v.ignored = nil
	if v.history != nil {
		v.history.close()
	}
}
