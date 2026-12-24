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

type analysisKey struct{}
type analysisScope struct {
	parent  context.Context
	mu      sync.Mutex
	version string
	pending map[borrowKey]*borrowWork
	active  int
}
type borrowKey struct {
	version string
	query   *taggerSlot
	digest  [sha256.Size]byte
}
type borrowWork struct {
	done    chan struct{}
	visit   chan struct{}
	cancel  context.CancelFunc
	readers int
	tree    *gotreesitter.Tree
	err     error
	facts   *TreeFacts
}

// WithAnalysisScope lets overlapping readers of one authorized operation and
// root share parses. Never carry it over an authority or revision change. It
// retains nothing once its readers leave. Shared parses follow ctx, not the
// reader that started them, and count toward the operation labelling ctx.
func WithAnalysisScope(ctx context.Context, version string) context.Context {
	return context.WithValue(ctx, analysisKey{}, &analysisScope{parent: ctx, version: version, pending: make(map[borrowKey]*borrowWork)})
}

// WithinAnalysisScope reports whether an analysis scope is already attached.
// Reuse it only while operating under the same authorized root and generation.
func WithinAnalysisScope(ctx context.Context) bool {
	g, _ := ctx.Value(analysisKey{}).(*analysisScope)
	return g != nil
}

// AttachAnalysisScope joins child to owner's scope. version must identify the
// same authority, root state and parser; another one, or an ended scope, fails.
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

// BorrowFacts lends tree to visit, which must not edit, release or keep it.
// Facts are detached. Readers of one analysis scope share a parse and a tags
// query. A grammar without a tags query still visits the tree.
func BorrowFacts(ctx context.Context, entry grammars.LangEntry, src []byte, visit func(*gotreesitter.Tree, TreeFacts) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = analysisPanic(entry.Name, len(src), r)
		}
	}()
	if visit == nil || entry.Language == nil {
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
		return group.borrow(ctx, entry, src, slot, visit)
	}
	tree, err := tsparse.Parse(ctx, entry.Language(), src, tsparse.Analysis)
	if err != nil {
		return err
	}
	defer tree.Release()
	facts, err := AnalyzeTree(ctx, entry, tree)
	if err != nil {
		return err
	}
	if err := visit(tree, facts); err != nil {
		return err
	}
	return ctx.Err()
}

// VisitTree gives visit a tree that the caller holds, with the promise of
// BorrowFacts that a panic in visit becomes its error.
func VisitTree(name string, tree *gotreesitter.Tree, facts TreeFacts, visit func(*gotreesitter.Tree, TreeFacts) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = analysisPanic(name, len(tree.Source()), r)
		}
	}()
	return visit(tree, facts)
}

func (s *analysisScope) borrow(ctx context.Context, entry grammars.LangEntry, src []byte, slot *taggerSlot, visit func(*gotreesitter.Tree, TreeFacts) error) error {
	if err := s.parent.Err(); err != nil {
		return err
	}
	if len(src) > tsparse.MaxAnalysisBytes {
		return pressure(entry.Name, len(src))
	}
	key := borrowKey{s.version, slot, sha256.Sum256(src)}
	w, err := s.acquire(key, entry.Name, src) //nolint:contextcheck // the shared parse follows the scope and outlives this reader
	if err != nil {
		return err
	}
	defer s.drop(key, w)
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
	if err := w.consume(ctx, entry.Name, slot, visit); err != nil {
		return err
	}
	return s.parent.Err()
}

func pressure(name string, size int) *tsparse.Failure {
	return &tsparse.Failure{Reason: string(gotreesitter.ParseStopMemoryBudget), Language: name, SourceBytes: size, Detail: "analysis scope is at capacity"}
}

func (s *analysisScope) acquire(key borrowKey, name string, src []byte) (*borrowWork, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.pending[key]; w != nil {
		w.readers++
		return w, nil
	}
	if s.active >= tsparse.MaxAnalysisFiles {
		return nil, pressure(name, len(src))
	}
	shared, cancel := context.WithCancel(s.parent)
	// The initiating reader can leave independently, including while the
	// parser is using these bytes.
	data := bytes.Clone(src)
	w := &borrowWork{done: make(chan struct{}), visit: make(chan struct{}, 1), readers: 1, cancel: cancel}
	s.pending[key] = w
	s.active++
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

func (s *analysisScope) drop(key borrowKey, w *borrowWork) {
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
	s.active--
	s.mu.Unlock()
}

func (w *borrowWork) consume(ctx context.Context, name string, slot *taggerSlot, visit func(*gotreesitter.Tree, TreeFacts) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.facts == nil {
		facts := TreeFacts{}
		if !slot.noTagger {
			extracted, failure := slot.extract(ctx, name, w.tree)
			if failure != nil {
				return failure
			}
			facts = extracted
		}
		w.facts = &facts
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := visit(w.tree, w.facts.clone()); err != nil {
		return err
	}
	return ctx.Err()
}

func (f TreeFacts) clone() TreeFacts {
	f.Tags = slices.Clone(f.Tags)
	f.Definitions = slices.Clone(f.Definitions)
	return f
}
