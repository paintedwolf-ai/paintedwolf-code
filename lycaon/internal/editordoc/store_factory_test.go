package editordoc

import storedb "github.com/lycaon/lycaon/internal/db"

func NewStore(database storedb.Handle) *Store {
	return NewStoreAt(database, storedb.DataDir(database))
}
