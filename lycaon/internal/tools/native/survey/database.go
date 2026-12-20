package survey

import (
	"context"
	"io/fs"
	"maps"
	"slices"
	"strings"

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
	MaxFiles     int
	files        map[string]databaseCapture
	loaded       bool
	narrow       map[string]error
	prefixes     map[string]prefixListing
	draftsAtPin  map[string]tools.EditorDocumentState
	blockedAtPin bool
	epoch        repochange.Epoch
	watched      bool
	history      *historyView
	index        []graph.File
	indexErr     error
	ignored      *sourcescope.Scope
}

type prefixListing struct {
	files []graph.File
	err   error
}

type scanSelection struct {
	exact  string
	prefix string
}

func (s scanSelection) full() bool { return s.exact == "" && s.prefix == "" }

func (s scanSelection) acceptsEntry(e sourcecatalog.Entry) bool {
	if s.exact != "" {
		return e.Path == s.exact || (e.IsDir && strings.HasPrefix(s.exact, e.Path+"/"))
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
	if s.exact != "" {
		if state, ok := all[s.exact]; ok {
			out[s.exact] = state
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

// FilesAt receives a planner-proven equality, never a glob. Prune siblings
// before capture and retain the same draft revisions for later statements.
func (v *DatabaseView) FilesAt(ctx context.Context, name string) ([]graph.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if name == "" || name == "." || !fs.ValidPath(name) {
		return nil, graph.ErrRevoked
	}
	if err, seen := v.narrow[name]; seen {
		if item, ok := v.files[name]; ok {
			return []graph.File{item.file}, err
		}
		return nil, err
	}
	if item, ok := v.files[name]; ok {
		return []graph.File{item.file}, nil
	}
	if v.loaded && v.indexErr == nil {
		return nil, nil
	}
	return v.scan(ctx, scanSelection{exact: name})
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
	// Resolve the profile once per admitted scan. Recheck its scope before
	// the first open. The graph retains the original context for every
	// delivery barrier, including when this scan supplied cached results.
	ctx, err := v.Boundary.WithToolProfileSnapshot(ctx, v.Tools.ProfileID())
	if err != nil {
		return nil, graph.ErrRevoked
	}
	if err := v.validateScope(ctx); err != nil {
		return nil, err
	}
	v.ensureScope()
	if err := v.beginScan(ctx); err != nil {
		return nil, err
	}
	drafts := sel.drafts(v.draftsAtPin)
	moduleDraft := drafts["go.mod"]
	delete(drafts, "go.mod")
	pinModule := moduleDraft.Absent
	capFiles := v.fileCap()
	var files []graph.File
	partial := false
	err = v.walkSources(ctx, func(e sourcecatalog.Entry) sourcecatalog.WalkStep {
		if !sel.acceptsEntry(e) {
			return sourcecatalog.WalkSkip
		}
		if sel.full() && (e.Path == "go.work" || e.Path == "vendor") {
			v.module.blocked = true
		}
		if e.Path == "go.mod" && moduleDraft.Absent {
			v.module.blocked = true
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
		if !v.ignored.AdmitFile(e.Path, "") {
			return sourcecatalog.WalkSkip
		}
		if !fs.FileMode(e.Mode).IsRegular() {
			return sourcecatalog.WalkSkip
		}
		if sel.full() && e.Path == "go.mod" {
			pinModule = e.Size <= moduleLimit
			return sourcecatalog.WalkContinue
		}
		if !databaseLanguage(e.Path) {
			return sourcecatalog.WalkContinue
		}
		if len(files) >= capFiles {
			partial = true
			return sourcecatalog.WalkStop
		}
		draft := drafts[e.Path]
		delete(drafts, e.Path)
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
		if !state.Absent || len(files) >= capFiles {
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
		return nil, err
	}
	if sel.full() && pinModule && !partial && err == nil {
		for _, file := range files {
			if file.Lang == "go" && !strings.Contains(file.Path, "/") {
				v.module.capture(ctx, v, moduleDraft)
				break
			}
		}
	}
	if !repochange.EpochCurrent(v.Root.Path, v.epoch) {
		return nil, graph.ErrRevoked
	}
	return v.finishScan(ctx, sel, files, err != nil || partial)
}

func (v *DatabaseView) beginScan(ctx context.Context) error {
	if v.files == nil {
		v.epoch = repochange.CurrentEpoch(v.Root.Path)
		v.watched = repochange.Coverage(v.Root.Path).Complete
		drafts, blocked, err := v.drafts(ctx)
		if err != nil {
			return graph.ErrRevoked
		}
		v.files = map[string]databaseCapture{}
		v.narrow = map[string]error{}
		v.prefixes = map[string]prefixListing{}
		v.draftsAtPin = drafts
		v.blockedAtPin = blocked
		v.module.blocked = blocked
		return nil
	}
	if !v.watched || !repochange.Coverage(v.Root.Path).Complete || !repochange.EpochCurrent(v.Root.Path, v.epoch) {
		// A second materialization needs affirmative continuity. Reusing an
		// already pinned path is safe even when full watch coverage is absent.
		return graph.ErrRevoked
	}
	return nil
}

func (v *DatabaseView) finishScan(ctx context.Context, sel scanSelection, files []graph.File, partial bool) ([]graph.File, error) {
	if sel.exact != "" {
		if partial {
			v.narrow[sel.exact] = graph.ErrInventoryPartial
		} else {
			v.narrow[sel.exact] = nil
		}
		return files, v.narrow[sel.exact]
	}
	if sel.prefix != "" {
		var listErr error
		if partial {
			listErr = graph.ErrInventoryPartial
		}
		v.prefixes[asciiLower(sel.prefix)] = prefixListing{files: files, err: listErr}
		return slices.Clone(files), listErr
	}
	return v.remember(ctx, files, partial)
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
	return []byte(s.text), nil
}

func (v *DatabaseView) Header(ctx context.Context, f graph.File) ([]byte, error) {
	if err := v.ValidateCapture(ctx, f); err != nil {
		return nil, err
	}
	s := v.files[f.Path]
	if s.oversized {
		return append([]byte(nil), s.header...), nil
	}
	return []byte(s.text[:min(len(s.text), graph.MaxHeaderBytes)]), nil
}

func (v *DatabaseView) Close() {
	for _, s := range v.files {
		s.close()
	}
	v.module.close()
	v.files = nil
	v.loaded = false
	v.narrow = nil
	v.prefixes = nil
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
