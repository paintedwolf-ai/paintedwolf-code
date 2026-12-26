package db

import (
	"errors"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// IsTransientLock reports a temporary SQLite contention error (SQLITE_BUSY or
// SQLITE_LOCKED) that can clear on a subsequent attempt without changing the
// store or query.
func IsTransientLock(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	code := se.Code() & 0xff
	return code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_LOCKED
}
