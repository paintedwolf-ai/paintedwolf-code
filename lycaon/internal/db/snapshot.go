package db

import (
	"context"
	"database/sql"
	"errors"
)

// ErrSnapshotReadOnly refuses a transaction inside a snapshot.
var ErrSnapshotReadOnly = errors.New("a snapshot starts no transaction of its own")

// InSnapshot lets repositories read through tx, so facts from several of them
// describe one moment. The caller ends tx.
func InSnapshot(tx *sql.Tx) Handle { return snapshot{tx} }

type snapshot struct{ *sql.Tx }

func (snapshot) BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error) {
	return nil, ErrSnapshotReadOnly
}

func (snapshot) Close() error { return nil }
