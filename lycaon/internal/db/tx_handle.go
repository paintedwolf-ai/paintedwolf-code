package db

import (
	"context"
	"database/sql"
	"errors"
)

var errNestedTransaction = errors.New("db: a handle on a transaction cannot begin another")

// txHandle serves a store from a transaction that its opener ends.
type txHandle struct {
	*sql.Tx
	dataDir string
}

// HandleOnTx returns a handle whose every statement runs in tx, a transaction of
// database, so stores built on it all read one state.
func HandleOnTx(database DBTX, tx *sql.Tx) Handle {
	return txHandle{Tx: tx, dataDir: DataDir(database)}
}

func (h txHandle) DataDir() string { return h.dataDir }

func (txHandle) BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error) {
	return nil, errNestedTransaction
}

func (txHandle) Close() error { return nil }
