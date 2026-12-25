package db

import (
	"context"
	"database/sql"
)

type readStateKey struct{}

// readState is a read transaction that the reads of one context share.
type readState struct {
	store *Store
	tx    *sql.Tx
}

// ReadingOneState returns a context whose reads through QueryContext and
// QueryRowContext all see one state of the store, until end is called. It holds
// one connection of the reader pool, and a write elsewhere goes on meanwhile.
func (s *Store) ReadingOneState(ctx context.Context) (state context.Context, end func(), err error) {
	tx, err := s.BeginReadTx(ctx)
	if err != nil {
		return nil, nil, err
	}
	return context.WithValue(ctx, readStateKey{}, readState{store: s, tx: tx}), func() { _ = tx.Rollback() }, nil
}

// StateRead returns the read transaction that ctx holds on database, or nil.
func StateRead(ctx context.Context, database ReadHandle) *sql.Tx {
	if state, ok := ctx.Value(readStateKey{}).(readState); ok && ReadHandle(state.store) == database {
		return state.tx
	}
	return nil
}
