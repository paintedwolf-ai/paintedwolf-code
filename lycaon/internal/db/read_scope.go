package db

import (
	"context"
	"database/sql"
	"sync"
)

type readScopeKeyType struct{}

// HandleUnwrapper may be implemented by Handle wrappers (such as test hooks)
// so ReadScope shares one pinned transaction with the underlying Handle.
type HandleUnwrapper interface {
	UnwrapHandle() Handle
}

func readScopeKey(h Handle) any {
	for {
		u, ok := h.(HandleUnwrapper)
		if !ok {
			return h
		}
		inner := u.UnwrapHandle()
		if inner == nil || inner == h {
			return h
		}
		h = inner
	}
}

// ReadScope pins at most one read-only SQLite snapshot transaction per Handle
// for the lifetime of a statement. Queries and snapshot reads using the scoped
// context reuse that pinned transaction without acquiring another connection
// from the reader pool.
type ReadScope struct {
	mu     sync.Mutex
	closed bool
	txs    map[any]*sql.Tx
}

// WithReadScope attaches a fresh ReadScope to ctx. The caller must call Close
// on the returned scope when the statement ends.
func WithReadScope(ctx context.Context) (context.Context, *ReadScope) {
	if ctx == nil {
		ctx = context.Background()
	}
	scope := &ReadScope{}
	return context.WithValue(ctx, readScopeKeyType{}, scope), scope
}

// WithoutReadScope returns a context detached from any active ReadScope so
// write-then-read operations observe their own commits instead of an earlier
// pinned read snapshot.
func WithoutReadScope(ctx context.Context) context.Context {
	if readScopeFrom(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, readScopeKeyType{}, (*ReadScope)(nil))
}

func readScopeFrom(ctx context.Context) *ReadScope {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(readScopeKeyType{}).(*ReadScope)
	return s
}

// Close rolls back every read-only snapshot transaction pinned in this scope.
// It is safe to call more than once.
func (s *ReadScope) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	txs := s.txs
	s.txs = nil
	s.mu.Unlock()
	for _, tx := range txs {
		if tx != nil {
			_ = tx.Rollback()
		}
	}
}

func (s *ReadScope) pin(ctx context.Context, database Handle) (*sql.Tx, bool, error) {
	key := readScopeKey(database)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		tx, err := BeginReadSnapshot(ctx, database)
		return tx, err == nil, err
	}
	if tx, ok := s.txs[key]; ok && tx != nil {
		s.mu.Unlock()
		return tx, false, nil
	}
	s.mu.Unlock()

	tx, err := BeginReadSnapshot(ctx, database)
	if err != nil {
		return nil, false, err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return tx, true, nil
	}
	if existing, ok := s.txs[key]; ok && existing != nil {
		s.mu.Unlock()
		_ = tx.Rollback()
		return existing, false, nil
	}
	if s.txs == nil {
		s.txs = make(map[any]*sql.Tx)
	}
	s.txs[key] = tx
	s.mu.Unlock()
	return tx, false, nil
}

// ReadSnapshot releases only a standalone read. A statement keeps its
// borrowed transaction until the entire statement finishes.
type ReadSnapshot struct {
	Tx    *sql.Tx
	owned bool
}

func (s ReadSnapshot) Release() error {
	if s.owned && s.Tx != nil {
		return s.Tx.Rollback()
	}
	return nil
}

// OpenReadSnapshot gives a reader that outlives a callback its own release.
func OpenReadSnapshot(ctx context.Context, database Handle) (ReadSnapshot, error) {
	if database == nil {
		return ReadSnapshot{}, nil
	}
	if scope := readScopeFrom(ctx); scope != nil {
		tx, owned, err := scope.pin(ctx, database)
		return ReadSnapshot{Tx: tx, owned: owned}, err
	}
	tx, err := BeginReadSnapshot(ctx, database)
	return ReadSnapshot{Tx: tx, owned: err == nil}, err
}

// InReadSnapshot runs fn in the statement's snapshot or a standalone read.
func InReadSnapshot(ctx context.Context, database Handle, fn func(*sql.Tx) error) error {
	view, err := OpenReadSnapshot(ctx, database)
	if err != nil {
		return err
	}
	defer func() { _ = view.Release() }()
	return fn(view.Tx)
}
