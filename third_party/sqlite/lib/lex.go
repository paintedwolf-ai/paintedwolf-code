package sqlite3

import (
	"modernc.org/libc"
	"unsafe"
)

// RestoreStatementChanges isolates SQLite's changes() from bookkeeping
// writes on a pinned connection. Mirror Xsqlite3_changes64's mutex boundary.
func RestoreStatementChanges(tls *libc.TLS, db uintptr, changes int64) {
	c := (*Tsqlite3)(unsafe.Pointer(db))
	Xsqlite3_mutex_enter(tls, c.Fmutex)
	c.FnChange = changes
	Xsqlite3_mutex_leave(tls, c.Fmutex)
}
func LexToken(tls *libc.TLS, p uintptr) (int, int32) {
	var token int32
	n := _sqlite3GetToken(tls, p, unsafe.Pointer(&token))
	return int(n), token
}
