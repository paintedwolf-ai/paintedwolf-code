package db

import (
	"errors"
	"fmt"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// ErrUniqueConflict reports a unique-index refusal that the typed reads before
// a write did not anticipate.
var ErrUniqueConflict = errors.New("write conflicts with a stored record")

// UniqueConflict wraps a unique-index refusal in ErrUniqueConflict and returns
// any other error unchanged.
func UniqueConflict(err error) error {
	if IsUniqueConstraint(err) {
		return fmt.Errorf("%w: %w", ErrUniqueConflict, err)
	}
	return err
}

// IsUniqueConstraint reports a primary-key or unique-index conflict.
func IsUniqueConstraint(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	switch sqliteErr.Code() {
	case sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY, sqlite3.SQLITE_CONSTRAINT_UNIQUE:
		return true
	default:
		return false
	}
}

// isCorrupt reports SQLite finding its own file damaged.
func isCorrupt(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	code := sqliteErr.Code() & 0xff
	return code == sqlite3.SQLITE_CORRUPT || code == sqlite3.SQLITE_NOTADB
}

// IsDiskFull reports SQLite refusing a write because its volume has no room.
func IsDiskFull(err error) bool {
	var sqliteErr *sqlite.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqlite3.SQLITE_FULL
}
