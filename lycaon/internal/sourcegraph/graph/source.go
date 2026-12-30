package graph

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Source pins an invocation's authority and immutable generations. The host
// closes it before releasing the view. Callers own the shared Cache.
type Source struct {
	// MaxFiles overrides the default MaxFiles cap when positive.
	MaxFiles                    int
	attach                      func(context.Context, Identity) (context.Context, error)
	requirements                GoRequirements
	moduleRead                  bool
	inventoryDigest, baseDigest string
	compact                     *summaryView
	prefixBind                  *prefixBinding
	outer                       sourceLayout
	subset                      *Source
	subsetKey                   string
	mu                          sync.Mutex
	cache                       *Cache
	transient                   relation.Budget
	view                        View
	parser                      Parser
	id                          Identity
	version                     string
	releases                    []func()
	liveReleases                []func()
	inventoryReleases           []func()
	historyReleases             []func()
	inventory                   []File
	packages                    pythonPackages
	modules                     moduleIndex
	partial                     bool
	loaded                      bool
	closed                      bool
	live                        *analysis
	comparison                  rows
	base                        View
}

var _ relation.LimitedSource = (*Source)(nil)

// NewSourceWithBudget charges parser scratch and invocation facts to the
// supplied budget. Only resident syntax uses the shared cache's budget.
func NewSourceWithBudget(cache *Cache, view View, parser Parser, transient relation.Budget) *Source {
	return &Source{cache: cache, transient: transient, view: view, id: view.Identity(), parser: parser, version: parser.Version()}
}

// NewScopedSource binds one authorized acquisition cohort to an immutable view.
// attach must retain the caller's cancellation and resource accounting.
func NewScopedSource(cache *Cache, view View, parser Parser, transient relation.Budget, attach func(context.Context, Identity) (context.Context, error)) *Source {
	s := NewSourceWithBudget(cache, view, parser, transient)
	s.attach = attach
	return s
}

func (s *Source) snapshotRow(ctx context.Context) []any {
	var meta SnapshotMeta
	if v, ok := s.view.(SnapshotMetaView); ok {
		meta = v.SnapshotMeta(ctx)
	}
	var generated, refreshing any
	if meta.GeneratedAt != "" {
		generated = meta.GeneratedAt
	}
	if meta.Refreshing != nil {
		refreshing = int64(0)
		if *meta.Refreshing {
			refreshing = int64(1)
		}
	}
	return []any{int64(relation.SchemaVersion), s.id.SnapshotID, s.id.Label, generated, refreshing}
}

func (s *Source) acquisition(ctx context.Context) (context.Context, error) {
	if err := s.valid(ctx); err != nil {
		return nil, err
	}
	if s.attach == nil {
		return ctx, nil
	}
	bound, err := s.attach(ctx, s.id)
	if err != nil {
		return nil, err
	}
	if bound == nil || s.view.Identity() != s.id {
		return nil, ErrRevoked
	}
	return bound, bound.Err()
}

func (s *Source) addCapabilities(ctx context.Context, r rows) {
	capabilities(r)
	if gv, ok := s.view.(GitCapabilityView); ok {
		gitCapabilities(r, gv.HasGitRepository(ctx))
	}
}

func (s *Source) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.attach = nil
	s.dropSubset()
	s.dropLive()
	if s.compact != nil {
		s.compact.releaseAllCallees()
	}
	s.dropInventory()
	s.packages = nil
	s.requirements = GoRequirements{}
	s.rollback(0)
	return nil
}

func (s *Source) rollback(mark int) {
	rollbackSlice(&s.releases, mark)
}

func rollbackSlice(dst *[]func(), mark int) {
	releases := *dst
	for i := len(releases) - 1; i >= mark; i-- {
		releases[i]()
		releases[i] = nil
	}
	*dst = releases[:mark]
}

func (s *Source) charge(ctx context.Context, n int64) error {
	return s.chargeTo(ctx, &s.releases, n)
}

func (s *Source) chargeTo(ctx context.Context, dst *[]func(), n int64) error {
	if room := relation.Room(ctx); room > 0 && s.transient != nil {
		probe, err := s.transient.Reserve(ctx, s.id.RootID, room)
		if err != nil {
			return err
		}
		defer probe()
	}
	free, err := s.cache.reserveTransient(ctx, s.id.RootID, n, s.transient)
	if err != nil {
		return err
	}
	*dst = append(*dst, free)
	return nil
}

func (s *Source) valid(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.closed || s.view.Identity() != s.id || s.id.RootID == "" || s.id.Visibility == "" || s.id.SnapshotID == "" || s.id.Label == "" || s.parser.Version() != s.version {
		return ErrRevoked
	}
	if err := s.view.Validate(ctx); err != nil {
		return err
	}
	s.cache.mu.Lock()
	defer s.cache.mu.Unlock()
	if s.cache.closed || s.cache.retired[s.id.RootID] {
		return ErrRevoked
	}
	return nil
}

func (s *Source) Load(ctx context.Context, tables []string) (relation.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load(ctx, tables, "")
}

var _ relation.PrefixSource = (*Source)(nil)

// Everything a source keeps between queries is there to be reused, and stands
// in the same account as the next query's work. A query first drops what it
// would not have made itself, so an earlier one never leaves it less room. The
// view pins the listing, bytes and history, which makes all of it repeatable.

// dropSubset releases the source kept for one path or prefix.
func (s *Source) dropSubset() {
	if s.subset != nil {
		_ = s.subset.Close()
	}
	s.subset, s.subsetKey = nil, ""
}

// dropLive releases the kept analysis and the comparison made beside it.
func (s *Source) dropLive() {
	s.live = nil
	rollbackSlice(&s.liveReleases, 0)
	s.comparison, s.base, s.baseDigest = nil, nil, ""
	rollbackSlice(&s.historyReleases, 0)
}

// dropIndex releases the file index. A callee's rows still being read keep
// their own charge until that reader finishes.
func (s *Source) dropIndex() {
	if s.compact != nil {
		s.compact.releaseRecentCallee()
		rollbackSlice(&s.compact.releases, 0)
		s.compact = nil
	}
}

// dropInventory releases the listing and the index made from it.
func (s *Source) dropInventory() {
	s.dropIndex()
	s.inventory, s.inventoryDigest, s.loaded, s.partial = nil, "", false, false
	rollbackSlice(&s.inventoryReleases, 0)
}

// keepIndex reports whether the file index held is the one this projection
// would build, and drops it or what other projections added to it.
func (s *Source) keepIndex(ctx context.Context, projection string) bool {
	v := s.compact
	if v == nil {
		return false
	}
	collected := projection == "definitions" || projection == "both"
	if v.room != relation.Room(ctx) || v.collected != collected || collected && v.projection != projection {
		s.dropIndex()
		return false
	}
	if v.projection != projection {
		v.dropProjection()
	}
	if projection != "callee" {
		v.releaseRecentCallee()
	}
	return true
}

func (s *Source) load(ctx context.Context, tables []string, prefix string) (relation.Snapshot, error) {
	ctx, err := s.acquisition(ctx)
	if err != nil {
		return relation.Snapshot{}, err
	}
	inventory, body, history := false, false, false
	for _, r := range tables {
		switch r {
		case "snapshot", "capabilities":
		case "files":
			inventory = true
		case "coverage", "diagnostics":
			body = true
		default:
			if slices.Contains(historical, r) {
				history = true
			} else if !slices.Contains(semantic, r) {
				return relation.Snapshot{}, errors.New("unknown graph relation")
			}
			body = true
		}
	}
	want := closure(tables)
	if inventory || body {
		if err := relation.RunPreparation(ctx, func(prepCtx context.Context) error {
			if err := s.list(prepCtx); err != nil {
				return err
			}
			if !body {
				return nil
			}
			return s.prepareParsers(prepCtx, tables, want, prefix)
		}); err != nil {
			return relation.Snapshot{}, err
		}
	}
	if want[packageRelation] && !s.moduleRead {
		if m, ok := s.view.(GoModuleView); ok {
			req, err := m.GoRequirements(ctx)
			if err != nil {
				return relation.Snapshot{}, err
			}
			s.requirements = req
		}
		s.moduleRead = true
	}
	if body {
		s.dropSubset()
		if prefix == "" && s.canProject(tables) {
			s.dropLive()
			return s.project(ctx, tables, "")
		}
		if prefix == "" || !want.bindings() {
			s.dropIndex()
		}
	}
	rows := make(rows)
	rows.add("snapshot", s.snapshotRow(ctx)...)
	if slices.Contains(tables, "capabilities") {
		s.addCapabilities(ctx, rows)
	}
	if inventory && body {
		rows["files"] = nil
		for _, f := range s.inventory {
			rows.add("files", f.Path, f.Lang, f.Digest)
		}
	}
	if body {
		if prefix != "" && want.bindings() {
			ext, err := s.prefixExportIndex(ctx)
			if err != nil {
				return relation.Snapshot{}, err
			}
			s.prefixBind = &prefixBinding{prefix: prefix, index: ext}
			defer func() { s.prefixBind = nil }()
		}
		if err := s.analyze(ctx, want, prefix); err != nil {
			return relation.Snapshot{}, err
		}
		for k, v := range s.live.rows {
			if want[k] || k == "diagnostics" || k == "coverage" {
				rows[k] = v
			}
		}
		ephemeral := false
		if history {
			comparison := s.comparison
			if comparison == nil {
				comparison = make(map[string][][]any)
				cache, err := s.compare(ctx, comparison)
				if err != nil {
					return relation.Snapshot{}, err
				}
				if cache {
					s.comparison = comparison
				} else {
					ephemeral = true
				}
			}
			if s.base != nil {
				if err := s.base.Validate(ctx); err != nil {
					return relation.Snapshot{}, err
				}
			}
			for name, values := range comparison {
				if name == "coverage" || name == "diagnostics" {
					rows[name] = append(slices.Clone(rows[name]), values...)
				} else if want[name] {
					rows[name] = values
				}
			}
		}
		if err := s.valid(ctx); err != nil {
			return relation.Snapshot{}, err
		}
		snap := s.snapshot(rows, inventory || body, history)
		snap.Ephemeral = ephemeral
		return snap, nil
	} else {
		a := newAnalysis(rows, want)
		if inventory {
			a.files(s.inventory, s.partial, s.modules)
		}
		a.finish()
	}
	if err := s.valid(ctx); err != nil {
		return relation.Snapshot{}, err
	}
	return s.snapshot(rows, inventory || body, history), nil
}

// Trim drops everything retained for later statements.
func (s *Source) Trim() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	kept := s.loaded || s.live != nil || s.subset != nil
	s.dropSubset()
	s.dropLive()
	s.dropInventory()
	return kept
}

func (s *Source) LoadLimited(ctx context.Context, tables []string) (relation.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.acquisition(ctx)
	if err != nil {
		return relation.Snapshot{}, err
	}
	for _, r := range tables {
		if !slices.Contains([]string{"snapshot", "capabilities", "files", "coverage", "diagnostics"}, r) && !slices.Contains(semantic, r) {
			return relation.Snapshot{}, ErrLimit
		}
	}
	if err := s.list(ctx); err != nil {
		return relation.Snapshot{}, err
	}
	want := closure(tables)
	rows := make(rows)
	rows.add("snapshot", s.snapshotRow(ctx)...)
	if slices.Contains(tables, "capabilities") {
		s.addCapabilities(ctx, rows)
	}
	a := newAnalysis(rows, want)
	a.files(s.inventory, s.partial, s.modules)
	for _, rel := range semantic {
		if want[rel] {
			rows[rel] = nil
		}
	}
	for _, f := range s.inventory {
		reason := "resource_limit"
		if _, ok := providers[f.Lang]; !ok {
			reason = "missing_grammar"
		} else if f.Size > MaxFileBytes {
			reason = "oversized"
		}
		a.omit(f, reason)
	}
	a.finish()
	if err := s.valid(ctx); err != nil {
		return relation.Snapshot{}, err
	}
	return s.snapshot(rows, true, false), nil
}

func (s *Source) fileCap() int {
	if s.MaxFiles > 0 {
		return s.MaxFiles
	}
	return MaxFiles
}

func (s *Source) list(ctx context.Context) error {
	if s.loaded {
		return nil
	}
	s.dropSubset()
	s.dropLive()
	files, err := s.view.Files(ctx)
	if err != nil && !errors.Is(err, ErrInventoryPartial) {
		return err
	}
	s.partial = err != nil
	if len(files) > s.fileCap() {
		return ErrLimit
	}
	n := int64(0)
	for _, f := range files {
		if !fs.ValidPath(f.Path) || f.Path == "." || strings.ContainsAny(f.Path, "\\\x00") || f.Size < 0 {
			return ErrRevoked
		}
		n += 512 + int64(len(f.Path)+len(f.Lang)+len(f.Digest))
	}
	if err := s.chargeTo(ctx, &s.inventoryReleases, n); err != nil {
		return err
	}
	defer func() {
		if !s.loaded {
			s.dropInventory()
		}
	}()
	s.inventory = slices.Clone(files)
	slices.SortFunc(s.inventory, func(a, b File) int { return cmp.Compare(a.Path, b.Path) })
	for i, f := range s.inventory {
		if i > 0 && f.Path == s.inventory[i-1].Path {
			return ErrRevoked
		}
	}
	if s.packages == nil {
		pk, err := s.resolvePythonPackages(ctx, s.inventory)
		if err != nil {
			return err
		}
		s.packages = pk
	}
	s.modules = partitionModules(s.inventory, s.packages)
	digest, err := s.digest(ctx)
	if err != nil {
		return err
	}
	s.inventoryDigest = digest
	// A wider scan can supply files or package markers that an incomplete path lookup missed.
	maps.DeleteFunc(s.paths, func(_ string, subset *Source) bool {
		return subset.partial || len(subset.modules.uncertain) > 0
	})
	s.loaded = true
	return nil
}

type rows map[string][][]any

func (r rows) add(table string, values ...any) { r[table] = append(r[table], values) }
