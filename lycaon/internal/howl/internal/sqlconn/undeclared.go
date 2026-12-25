package sqlconn

import (
	"errors"

	"modernc.org/sqlite/vtab"
)

var errUndeclared = errors.New("the host no longer declares this relation")

// Undeclared stands for a relation that a saved database still names and the
// host no longer declares. SQLite connects a table before it drops it, so
// refusing the connection would keep the name for ever. It cannot be read.
func Undeclared(c vtab.Context) (vtab.Table, error) {
	return undeclared{}, c.Declare("CREATE TABLE undeclared(gone PRIMARY KEY)")
}

type undeclared struct{}

func (undeclared) BestIndex(*vtab.IndexInfo) error { return errUndeclared }
func (undeclared) Open() (vtab.Cursor, error)      { return nil, errUndeclared }
func (undeclared) Disconnect() error               { return nil }
func (undeclared) Destroy() error                  { return nil }
