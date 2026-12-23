package graph

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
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
	calls                       *callIndex
	requirements                GoRequirements
	moduleRead                  bool
	inventoryDigest, baseDigest string
	compact                     *summaryView
	prefixBind                  *prefixBinding
	outer                       sourceLayout
	paths                       map[string]*Source
	mu                          sync.Mutex
	cache                       *Cache
	transient                   relation.Budget
	view                        View
	parser                      Parser
	id                          Identity
	version                     string
	releases                    []func()
	liveReleases                []func()
	inventory                   []File
	partial                     bool
	loaded                      bool
	closed                      bool
	live                        *analysis
	comparison                  rows
	base                        View
	callRowsBuilt               uint64
}

var _ relation.LimitedSource = (*Source)(nil)

// NewSourceWithBudget charges parser scratch and invocation facts to the
// supplied budget. Only resident syntax uses the shared cache's budget.
func NewSourceWithBudget(cache *Cache, view View, parser Parser, transient relation.Budget) *Source {
	return &Source{cache: cache, transient: transient, view: view, id: view.Identity(), parser: parser, version: parser.Version()}
}

// NewScopedSource binds one authorized acquisition cohort to an immutable view.
// attach must retain the caller's cancellation and resource accounting. Only
// graph preparation uses it. A foreground lookup never asks for source intake.
func NewScopedSource(cache *Cache, view View, parser Parser, transient relation.Budget, attach func(context.Context, Identity) (context.Context, error)) *Source {
	s := NewSourceWithBudget(cache, view, parser, transient)
	s.attach = attach
	return s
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

func (s *Source) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.attach = nil
	s.paths = nil
	s.live = nil
	rollbackSlice(&s.liveReleases, 0)
	s.calls = nil
	if s.compact != nil {
		s.compact.release()
	}
	s.compact = nil
	s.comparison = nil
	s.base = nil
	s.inventory = nil
	s.requirements = GoRequirements{}
	s.rollback(0)
	return nil
}

// CallRowsBuilt returns the number of calls relation rows constructed by this
// source across its lifetime.
func (s *Source) CallRowsBuilt() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.callRowsBuilt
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

// dropLive releases every analysis kept for reuse. A file index is built only
// after it: beside another statement's analysis it would keep fewer files.
func (s *Source) dropLive() {
	s.live = nil
	rollbackSlice(&s.liveReleases, 0)
	s.dropOtherSubsetsLive(nil)
}

func (s *Source) dropOtherSubsetsLive(keep *Source) {
	for _, subset := range s.paths {
		if subset != keep {
			subset.mu.Lock()
			subset.live = nil
			rollbackSlice(&subset.liveReleases, 0)
			subset.mu.Unlock()
		}
	}
}

func (s *Source) dropUnusedCompact() {
	if s.compact != nil && len(s.compact.liveCallees) == 0 {
		s.compact.release()
		s.compact = nil
	}
}

// matchRoom drops a file index built leaving different room. It kept other
// files, and what a statement answers must not depend on an earlier one.
func (s *Source) matchRoom(ctx context.Context) {
	if s.compact != nil && s.compact.room != relation.Room(ctx) {
		s.dropUnusedCompact()
	}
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
		if err := s.list(ctx); err != nil {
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
		s.dropLive()
		return s.project(ctx, tables, "")
	}
	s.dropOtherSubsetsLive(nil)
	if !body || prefix == "" || !want.bindings() {
		s.dropUnusedCompact()
	}
	rows := make(rows)
	rows.add("snapshot", int64(relation.SchemaVersion), s.id.SnapshotID, s.id.Label)
	if slices.Contains(tables, "capabilities") {
		capabilities(rows)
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
		if err := s.analyze(ctx, want, prefix, nil); err != nil {
			return relation.Snapshot{}, err
		}
		for k, v := range s.live.rows {
			if want[k] || k == "diagnostics" || k == "coverage" {
				rows[k] = v
			}
		}
		if history {
			if s.comparison == nil {
				comparison := make(map[string][][]any)
				if err := s.compare(ctx, comparison); err != nil {
					return relation.Snapshot{}, err
				}
				s.comparison = comparison
			}
			if s.base != nil {
				if err := s.base.Validate(ctx); err != nil {
					return relation.Snapshot{}, err
				}
			}
			for name, values := range s.comparison {
				if name == "coverage" || name == "diagnostics" {
					rows[name] = append(slices.Clone(rows[name]), values...)
				} else if want[name] {
					rows[name] = values
				}
			}
		}
	} else {
		a := newAnalysis(rows, want)
		if inventory {
			a.files(s.inventory, s.partial)
		}
		a.finish()
	}
	if err := s.valid(ctx); err != nil {
		return relation.Snapshot{}, err
	}
	return s.snapshot(rows, inventory || body, history), nil
}

// Trim drops the analysis retained for later statements.
func (s *Source) Trim() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.calls != nil || s.comparison != nil {
		return false
	}
	if s.live != nil {
		s.live = nil
		rollbackSlice(&s.liveReleases, 0)
		return true
	}
	for _, subset := range s.paths {
		if subset.Trim() {
			return true
		}
	}
	if s.compact != nil && len(s.compact.liveCallees) == 0 {
		s.compact.release()
		s.compact = nil
		return true
	}
	return false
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
	rows.add("snapshot", int64(relation.SchemaVersion), s.id.SnapshotID, s.id.Label)
	if slices.Contains(tables, "capabilities") {
		capabilities(rows)
	}
	a := newAnalysis(rows, want)
	a.files(s.inventory, s.partial)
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
	digest, err := s.digest(ctx)
	if err != nil {
		return err
	}
	s.inventoryDigest = digest
	s.loaded = true
	return nil
}

type rows map[string][][]any

func (r rows) add(table string, values ...any) { r[table] = append(r[table], values) }
