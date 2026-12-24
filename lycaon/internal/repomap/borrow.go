package repomap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

const maxAnalysisFiles = 4

type analysisKey struct{}
type activeHostKey struct{}
type analysisScope struct {
	parent                  context.Context
	lease                   func(context.Context) (context.Context, context.CancelFunc, error)
	mu                      sync.Mutex
	version                 string
	pending                 map[borrowKey]*borrowWork
	active, bytes, releases int
}
type borrowKey struct {
	version string
	query   *taggerSlot
	digest  [sha256.Size]byte
}
type borrowWork struct {
	done      chan struct{}
	visit     chan struct{}
	cancel    context.CancelFunc
	readers   int
	tree      *gotreesitter.Tree
	err       error
	defs, nav *TreeFacts
}

// WithAnalysisScope creates a new in-flight group for one authorized operation
// and root. Never carry this context over an authority or revision change.
// Distinct invocations cannot share flights, even for the same version.
// The scope retains no completed parse, projection, or source cache.
// Attach parse observers before establishing this scope; the first caller
// can return independently, so its private context never drives a shared parse.
func WithAnalysisScope(ctx context.Context, version string) context.Context {
	// Admission belongs to each reader. Parse lifetime, deadlines and
	// observers belong to the authorized operation, even if the first
	// reader leaves. Only a private embedded visit follows both lifetimes.
	lease := func(reader context.Context) (context.Context, context.CancelFunc, error) {
		if err := reader.Err(); err != nil {
			return nil, nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		work, cancel := context.WithCancel(ctx)
		return work, cancel, nil
	}
	return context.WithValue(ctx, analysisKey{}, &analysisScope{parent: ctx, lease: lease, version: version, pending: make(map[borrowKey]*borrowWork)})
}

// WithinAnalysisScope reports whether an analysis scope is already attached.
// Reuse it only while operating under the same authorized root and generation.
func WithinAnalysisScope(ctx context.Context) bool {
	g, _ := ctx.Value(analysisKey{}).(*analysisScope)
	return g != nil
}

// AttachAnalysisScope carries only an existing cohort into a sibling
// operation context. The lease owner must verify the same authority and pass
// its exact identity token (including root incarnation, visibility, revision
// and parser version). A mismatched or retired cohort is never substituted.
func AttachAnalysisScope(child, owner context.Context, version string) (context.Context, error) {
	if err := child.Err(); err != nil {
		return nil, err
	}
	if err := owner.Err(); err != nil {
		return nil, err
	}
	g, _ := owner.Value(analysisKey{}).(*analysisScope)
	if g == nil || version == "" || g.version != version {
		return nil, errors.New("repomap: analysis scope mismatch")
	}
	if err := g.parent.Err(); err != nil {
		return nil, err
	}
	return context.WithValue(child, analysisKey{}, g), nil
}

// RegionVisitor borrows a well-formed child tree and detached local facts.
// Start and end are the half-open host byte range. Release belongs to the
// host. A region without such a tree is a gap in the host's facts instead.
type RegionVisitor func(start, end int, language string, tree *gotreesitter.Tree, facts TreeFacts) error

// BorrowNavigation visits each mapped child before visiting the host.
// If a peer already derived navigation, only the released child trees are
// reacquired, under the same parse limits and observation as the cold path.
func BorrowNavigation(ctx context.Context, entry grammars.LangEntry, src []byte, region RegionVisitor, visit func(*gotreesitter.Tree, TreeFacts) error) error {
	return borrowFacts(ctx, entry, src, NavigationFacts, region, visit)
}

// BorrowFacts supplies a read-only, exclusively borrowed tree during visit.
// Never edit, release or keep tree, its source or any node. Facts are detached.
// Without a scope this owns a single parse. Concurrent scoped readers can
// share one parse and one tags query. Missing tag support still permits a
// syntax visitor. The ...WithTree ownership-transfer APIs remain exclusive.
func BorrowFacts(ctx context.Context, entry grammars.LangEntry, src []byte, scope FactScope, visit func(*gotreesitter.Tree, TreeFacts) error) error {
	return borrowFacts(ctx, entry, src, scope, nil, visit)
}

func borrowFacts(ctx context.Context, entry grammars.LangEntry, src []byte, scope FactScope, region RegionVisitor, visit func(*gotreesitter.Tree, TreeFacts) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = analysisPanic(entry.Name, len(src), r)
		}
	}()
	if visit == nil || entry.Language == nil || scope > NavigationFacts {
		return errors.New("repomap: invalid tree borrow")
	}
	if failure := tsparse.CancellationFailure(ctx, entry.Name, len(src)); failure != nil {
		return failure
	}
	if group, _ := ctx.Value(analysisKey{}).(*analysisScope); group != nil {
		slot := defaultTaggerCache.slot(entry)
		if failure := slot.failure(entry.Name, len(src)); failure != nil {
			return failure
		}
		return group.borrow(ctx, entry, src, slot, scope, region, visit)
	}
	return borrowDirect(ctx, entry, src, scope, region, visit, nil)
}

func borrowDirect(ctx context.Context, entry grammars.LangEntry, src []byte, scope FactScope, region RegionVisitor, visit func(*gotreesitter.Tree, TreeFacts) error, owner *analysisScope) error {
	tree, err := tsparse.Parse(ctx, entry.Language(), src, tsparse.Analysis)
	if err != nil {
		return err
	}
	defer owner.release(tree)
	requested := scope
	if region != nil {
		requested = DefinitionFacts
	}
	facts, err := AnalyzeTree(ctx, entry, tree, requested)
	if err != nil {
		return err
	}
	if region != nil && facts.HasTagger {
		var failure *tsparse.Failure
		facts, failure = facts.navigation(ctx, entry.Name, tree, region)
		if failure != nil {
			return failure
		}
	}
	if err := visit(tree, facts); err != nil {
		return err
	}
	return ctx.Err()
}

func (s *analysisScope) borrow(ctx context.Context, entry grammars.LangEntry, src []byte, slot *taggerSlot, scope FactScope, region RegionVisitor, visit func(*gotreesitter.Tree, TreeFacts) error) error {
	if err := s.parent.Err(); err != nil {
		return err
	}
	if len(src) > tsparse.MaxSourceBytes {
		return pressure(entry.Name, len(src))
	}
	key := borrowKey{s.version, slot, sha256.Sum256(src)}
	w, err := s.acquire(ctx, key, entry.Name, src)
	if err != nil {
		return err
	}
	defer s.drop(key, w, len(src))
	select {
	case <-s.parent.Done():
		return s.parent.Err()
	case <-ctx.Done():
		return ctx.Err()
	case <-w.done:
	}
	if w.err != nil {
		return parseFailure(w.err, entry.Name, len(src))
	}
	// The cohort is sealed before callbacks run. No new request (including
	// recursive visits from this callback) can wait for its own tree.
	select {
	case <-s.parent.Done():
		return s.parent.Err()
	case <-ctx.Done():
		return ctx.Err()
	case w.visit <- struct{}{}:
	}
	defer func() { <-w.visit }()
	if err := s.parent.Err(); err != nil {
		return err
	}
	if err := w.consume(context.WithValue(ctx, activeHostKey{}, s), entry.Name, slot, scope, region, visit); err != nil {
		return err
	}
	return s.parent.Err()
}

func pressure(name string, size int) *tsparse.Failure {
	return &tsparse.Failure{Reason: string(gotreesitter.ParseStopMemoryBudget), Language: name, SourceBytes: size, Detail: "analysis scope is at capacity"}
}

func (s *analysisScope) acquire(ctx context.Context, key borrowKey, name string, src []byte) (*borrowWork, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.pending[key]; w != nil {
		w.readers++
		return w, nil
	}
	if s.active >= maxAnalysisFiles {
		return nil, pressure(name, len(src))
	}
	shared, cancel, err := s.lease(ctx)
	if err != nil {
		return nil, err
	}
	// The initiating reader can leave independently, including while the
	// parser is using these bytes. Charge one copy per active host parse.
	data := bytes.Clone(src)
	w := &borrowWork{done: make(chan struct{}), visit: make(chan struct{}, 1), readers: 1, cancel: cancel}
	s.pending[key] = w
	s.active++
	s.bytes += len(data)
	go func() {
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				w.err = analysisPanic(name, len(data), r)
			}
			s.mu.Lock()
			if s.pending[key] == w {
				delete(s.pending, key)
			}
			close(w.done)
			s.mu.Unlock()
		}()
		w.tree, w.err = tsparse.Parse(shared, key.query.language, data, tsparse.Analysis)
	}()
	return w, nil
}

func (s *analysisScope) drop(key borrowKey, w *borrowWork, size int) {
	s.mu.Lock()
	w.readers--
	if w.readers > 0 {
		s.mu.Unlock()
		return
	}
	if s.pending[key] == w {
		delete(s.pending, key)
	}
	s.mu.Unlock()
	w.cancel()
	<-w.done
	if w.tree != nil {
		s.release(w.tree)
	}
	s.mu.Lock()
	s.active--
	s.bytes -= size
	s.mu.Unlock()
}

func (s *analysisScope) release(tree *gotreesitter.Tree) {
	tree.Release()
	if s != nil {
		s.mu.Lock()
		s.releases++
		s.mu.Unlock()
	}
}

func (w *borrowWork) consume(ctx context.Context, name string, slot *taggerSlot, scope FactScope, region RegionVisitor, visit func(*gotreesitter.Tree, TreeFacts) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.defs == nil {
		f := TreeFacts{}
		if !slot.noTagger {
			facts, failure := slot.extract(ctx, name, w.tree, DefinitionFacts)
			if failure != nil {
				return failure
			}
			f = facts
		}
		w.defs = &f
	}
	selected := w.defs
	if scope == NavigationFacts && selected.HasTagger {
		if w.nav == nil {
			facts, failure := selected.navigation(ctx, name, w.tree, region)
			if failure != nil {
				return failure
			}
			w.nav = &facts
		} else if region != nil && filekind.EmbedsScripts(name) {
			// A prior visitor could not retain the child trees. Run the
			// canonical region walk on this live host for the new visitor,
			// including its own syntax health and admission checks.
			_, child := extractStructuralUnits(ctx, name, w.tree.Language(), w.tree, w.tree.Source(), selected.Definitions, region)
			if child.failure != nil {
				return child.failure
			}
		}
		selected = w.nav
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := visit(w.tree, selected.clone()); err != nil {
		return err
	}
	return ctx.Err()
}

func (f TreeFacts) clone() TreeFacts {
	f.Tags = slices.Clone(f.Tags)
	f.Definitions = slices.Clone(f.Definitions)
	f.Calls = slices.Clone(f.Calls)
	f.Units = slices.Clone(f.Units)
	f.Callables = slices.Clone(f.Callables)
	f.Embedded = slices.Clone(f.Embedded)
	for i := range f.Embedded {
		f.Embedded[i].Tags = slices.Clone(f.Embedded[i].Tags)
	}
	f.Gaps = slices.Clone(f.Gaps)
	return f
}
