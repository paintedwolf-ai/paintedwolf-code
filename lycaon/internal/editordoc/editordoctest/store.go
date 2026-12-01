// Package editordoctest builds editor storage from fixture database paths.
package editordoctest

import (
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/editordoc"
)

func NewStore(database db.Handle) *editordoc.Store {
	return editordoc.NewStoreAt(database, db.DataDir(database))
}
