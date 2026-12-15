package repomap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

const (
	maxAnalysisFiles = 4
	maxAnalysisBytes = 4 << 20
)

type analysisKey struct{}
type analysisScope struct {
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
func WithAnalysisScope(ctx context.Context, version string) context.Context {
	return context.WithValue(ctx, analysisKey{}, &analysisScope{version: version, pending: make(map[borrowKey]*borrowWork)})
}

// BorrowFacts supplies a read-only, exclusively borrowed tree during visit.
// Never edit, release or keep tree, its source or any node. Facts are detached.
// Without a scope this owns a single parse. Concurrent scoped readers can
// share one parse and one tags query. Missing tag support still permits a
// syntax visitor. The ...WithTree ownership-transfer APIs remain exclusive.
func BorrowFacts(ctx context.Context, entry grammars.LangEntry, src []byte, scope FactScope, visit func(*gotreesitter.Tree, TreeFacts) error) (err error) {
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
	slot := defaultTaggerCache.slot(entry)
	if failure := slot.failure(entry.Name, len(src)); failure != nil {
		return failure
	}
	if group, _ := ctx.Value(analysisKey{}).(*analysisScope); group != nil {
		return group.borrow(ctx, entry, src, slot, scope, visit)
	}
	tree, err := tsparse.Parse(ctx, entry.Language(), src, tsparse.Analysis)
	if err != nil {
		return err
	}
	defer tree.Release()
	w := borrowWork{tree: tree}
	return w.consume(ctx, entry.Name, slot, scope, visit)
}

func (s *analysisScope) borrow(ctx context.Context, entry grammars.LangEntry, src []byte, slot *taggerSlot, scope FactScope, visit func(*gotreesitter.Tree, TreeFacts) error) error {
	if len(src) > maxAnalysisBytes {
		return pressure(entry.Name, len(src))
	}
	key := borrowKey{s.version, slot, sha256.Sum256(src)}
	w := s.acquire(ctx, key, entry, src)
	if w == nil {
		return pressure(entry.Name, len(src))
	}
	defer s.drop(key, w, len(src))
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.done:
	}
	if w.err != nil {
		return w.err
	}
	// The cohort is sealed before callbacks run. No new request (including
	// recursive visits from this callback) can wait for its own tree.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case w.visit <- struct{}{}:
	}
	defer func() { <-w.visit }()
	return w.consume(ctx, entry.Name, slot, scope, visit)
}

func pressure(name string, size int) *tsparse.Failure {
	return &tsparse.Failure{Reason: string(gotreesitter.ParseStopMemoryBudget), Language: name, SourceBytes: size, Detail: "analysis scope is at capacity"}
}

func (s *analysisScope) acquire(ctx context.Context, key borrowKey, entry grammars.LangEntry, src []byte) *borrowWork {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.pending[key]; w != nil {
		w.readers++
		return w
	}
	if s.active >= maxAnalysisFiles {
		return nil
	}
	// The initiating reader can leave independently, including while the
	// parser is using these bytes. Charge one copy per active host parse.
	data := bytes.Clone(src)
	shared, cancel := context.WithCancel(context.WithoutCancel(ctx))
	w := &borrowWork{done: make(chan struct{}), visit: make(chan struct{}, 1), readers: 1, cancel: cancel}
	s.pending[key] = w
	s.active++
	s.bytes += len(data)
	go func() {
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				w.err = analysisPanic(entry.Name, len(data), r)
			}
			s.mu.Lock()
			if s.pending[key] == w {
				delete(s.pending, key)
			}
			close(w.done)
			s.mu.Unlock()
		}()
		w.tree, w.err = tsparse.Parse(shared, entry.Language(), data, tsparse.Analysis)
	}()
	return w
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
		w.tree.Release()
	}
	s.mu.Lock()
	if w.tree != nil {
		s.releases++
	}
	s.active--
	s.bytes -= size
	s.mu.Unlock()
}

func (w *borrowWork) consume(ctx context.Context, name string, slot *taggerSlot, scope FactScope, visit func(*gotreesitter.Tree, TreeFacts) error) error {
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
			facts, failure := selected.navigation(ctx, name, w.tree)
			if failure != nil {
				return failure
			}
			w.nav = &facts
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
	return f
}
