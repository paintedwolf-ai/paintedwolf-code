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
	attach                      func(context.Context, Identity) (context.Context, error)
	requirements                GoRequirements
	moduleRead                  bool
	inventoryDigest, baseDigest string
	compact                     *moduleView
	paths                       map[string]*Source
	mu                          sync.Mutex
	cache                       *Cache
	transient                   relation.Budget
	view                        View
	parser                      Parser
	id                          Identity
	version                     string
	releases                    []func()
	inventory                   []File
	packages                    pythonPackages
	modules                     moduleIndex
	partial                     bool
	loaded                      bool
	closed                      bool
	live                        *analysis
	liveMark                    int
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
	s.paths = nil
	s.live = nil
	s.compact = nil
	s.comparison = nil
	s.base = nil
	s.inventory = nil
	s.packages = nil
	s.requirements = GoRequirements{}
	s.rollback(0)
	return nil
}

func (s *Source) rollback(mark int) {
	for i := len(s.releases) - 1; i >= mark; i-- {
		s.releases[i]()
		s.releases[i] = nil
	}
	s.releases = s.releases[:mark]
}

func (s *Source) charge(ctx context.Context, n int64) error {
	free, err := s.cache.reserveTransient(ctx, s.id.RootID, n, s.transient)
	if err != nil {
		return err
	}
	s.releases = append(s.releases, free)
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

// LoadPrefix analyzes only the files a path prefix can match. Relations
// that need the whole inventory or history are answered unscoped.
func (s *Source) LoadPrefix(ctx context.Context, tables []string, prefix string) (relation.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range tables {
		if !relation.PrefixLocal(r) {
			prefix = ""
		}
	}
	return s.load(ctx, tables, prefix)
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
	if body && prefix == "" && s.canProject(tables) {
		return s.project(ctx, tables, "")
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

// Trim drops the analysis retained for later statements. Only plain
// analysis may hold charges after liveMark; other retained state keeps it.
func (s *Source) Trim() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.live == nil || !s.trimmable() {
		return false
	}
	s.live = nil
	s.rollback(s.liveMark)
	return true
}

func (s *Source) trimmable() bool {
	return s.compact == nil && s.comparison == nil && len(s.paths) == 0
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

func (s *Source) list(ctx context.Context) error {
	if s.loaded {
		return nil
	}
	files, err := s.view.Files(ctx)
	if err != nil && !errors.Is(err, ErrInventoryPartial) {
		return err
	}
	s.partial = err != nil
	if len(files) > MaxFiles {
		return ErrLimit
	}
	n := int64(0)
	for _, f := range files {
		if !fs.ValidPath(f.Path) || f.Path == "." || strings.ContainsAny(f.Path, "\\\x00") || f.Size < 0 {
			return ErrRevoked
		}
		n += 512 + int64(len(f.Path)+len(f.Lang)+len(f.Digest))
	}
	if err := s.charge(ctx, n); err != nil {
		return err
	}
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
