package sqlite

import (
	"errors"
	"sync"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// Session records row changes on one database of a connection through
// SQLite's session extension. Tables without a declared primary key are
// recorded by rowid. Use it only on the connection's own goroutine, and
// delete it before closing the connection.
type Session struct {
	c *conn
	p uintptr
}

var sessionFilters = struct {
	mu sync.RWMutex
	m  map[uintptr]func(string) bool
}{m: make(map[uintptr]func(string) bool)}

// NewSession attaches every table of schema that record accepts, including
// tables created after the session starts. Virtual tables are never recorded.
func (c *conn) NewSession(schema string, record func(table string) bool) (*Session, error) {
	if record == nil {
		return nil, errors.New("session table filter required")
	}
	zSchema, err := libc.CString(schema)
	if err != nil {
		return nil, err
	}
	defer libc.Xfree(c.tls, zSchema)
	pp := c.tls.Alloc(int(unsafe.Sizeof(uintptr(0))))
	defer c.tls.Free(int(unsafe.Sizeof(uintptr(0))))
	*(*uintptr)(unsafe.Pointer(pp)) = 0
	if rc := sqlite3.Xsqlite3session_create(c.tls, c.db, zSchema, pp); rc != sqlite3.SQLITE_OK {
		return nil, c.errstr(rc)
	}
	s := &Session{c: c, p: *(*uintptr)(unsafe.Pointer(pp))}
	arg := c.tls.Alloc(4)
	defer c.tls.Free(4)
	*(*int32)(unsafe.Pointer(arg)) = 1
	if rc := sqlite3.Xsqlite3session_object_config(c.tls, s.p, sqlite3.SQLITE_SESSION_OBJCONFIG_ROWID, arg); rc != sqlite3.SQLITE_OK || *(*int32)(unsafe.Pointer(arg)) != 1 {
		sqlite3.Xsqlite3session_delete(c.tls, s.p)
		return nil, errors.New("session rowid recording unavailable")
	}
	sessionFilters.mu.Lock()
	sessionFilters.m[s.p] = record
	sessionFilters.mu.Unlock()
	sqlite3.Xsqlite3session_table_filter(c.tls, s.p, cFuncPointer(sessionFilterTrampoline), s.p)
	if rc := sqlite3.Xsqlite3session_attach(c.tls, s.p, 0); rc != sqlite3.SQLITE_OK {
		s.Delete()
		return nil, c.errstr(rc)
	}
	return s, nil
}

// SessionTableInfo is the authorizer request a session makes the first time
// it records a change to table, and again after the table gains columns. It
// is prepared while the recorded statement steps, so the authorizer installed
// for that statement decides it. A denial is kept by the session and returned
// by Changeset.
func SessionTableInfo(schema, table string) (code AuthorizerActionCode, pragma, arg, database string) {
	return AuthPragma, "table_xinfo", table, schema
}

// SessionDefaults is the authorizer request a session makes when a table
// gains columns and a later write expands earlier recorded changes with the
// new column defaults.
func SessionDefaults() (code AuthorizerActionCode, x, y, database string) {
	return AuthSelect, "", "", ""
}

func sessionFilterTrampoline(_ *libc.TLS, ctx, zTab uintptr) int32 {
	sessionFilters.mu.RLock()
	record := sessionFilters.m[ctx]
	sessionFilters.mu.RUnlock()
	if record == nil || zTab == 0 || !record(libc.GoString(zTab)) {
		return 0
	}
	return 1
}

// Changeset returns the net changes against each row's state when the
// session first saw it. Changes later rolled back are absent.
func (s *Session) Changeset() ([]byte, error) {
	if s == nil || s.p == 0 {
		return nil, errors.New("session closed")
	}
	tls := s.c.tls
	pn := tls.Alloc(4)
	defer tls.Free(4)
	pp := tls.Alloc(int(unsafe.Sizeof(uintptr(0))))
	defer tls.Free(int(unsafe.Sizeof(uintptr(0))))
	*(*uintptr)(unsafe.Pointer(pp)) = 0
	if rc := sqlite3.Xsqlite3session_changeset(tls, s.p, pn, pp); rc != sqlite3.SQLITE_OK {
		return nil, s.c.errstr(rc)
	}
	return takeBuffer(tls, *(*int32)(unsafe.Pointer(pn)), *(*uintptr)(unsafe.Pointer(pp))), nil
}

// Delete releases the session. It is safe to call more than once.
func (s *Session) Delete() {
	if s == nil || s.p == 0 {
		return
	}
	sessionFilters.mu.Lock()
	delete(sessionFilters.m, s.p)
	sessionFilters.mu.Unlock()
	sqlite3.Xsqlite3session_delete(s.c.tls, s.p)
	s.p = 0
}

// ApplyChangeset applies a changeset to the connection's main database.
// Any conflict aborts the whole application: it never replaces or omits.
func (c *conn) ApplyChangeset(changeset []byte) error {
	return c.ApplyChangesetFiltered(changeset, nil)
}

// ApplyChangesetFiltered applies a changeset to the connection's main database
// for tables accepted by filter (or every table when filter is nil). Any
// conflict aborts the whole application: it never replaces or omits.
func (c *conn) ApplyChangesetFiltered(changeset []byte, filter func(table string) bool) error {
	if len(changeset) == 0 {
		return nil
	}
	p, err := copyIn(c.tls, changeset)
	if err != nil {
		return err
	}
	defer sqlite3.Xsqlite3_free(c.tls, p)
	var xFilter, pCtx uintptr
	if filter != nil {
		sessionFilters.mu.Lock()
		sessionFilters.m[p] = filter
		sessionFilters.mu.Unlock()
		defer func() {
			sessionFilters.mu.Lock()
			delete(sessionFilters.m, p)
			sessionFilters.mu.Unlock()
		}()
		xFilter = cFuncPointer(sessionFilterTrampoline)
		pCtx = p
	}
	if rc := sqlite3.Xsqlite3changeset_apply(c.tls, c.db, int32(len(changeset)), p, xFilter, cFuncPointer(abortOnConflict), pCtx); rc != sqlite3.SQLITE_OK {
		return c.errstr(rc)
	}
	return nil
}

func abortOnConflict(_ *libc.TLS, _ uintptr, _ int32, _ uintptr) int32 {
	return sqlite3.SQLITE_CHANGESET_ABORT
}

// ConcatChangesets combines two changesets recorded in order into one with
// the same net effect.
func ConcatChangesets(left, right []byte) ([]byte, error) {
	if len(left) == 0 {
		return append([]byte(nil), right...), nil
	}
	if len(right) == 0 {
		return append([]byte(nil), left...), nil
	}
	tls := libc.NewTLS()
	defer tls.Close()
	a, err := copyIn(tls, left)
	if err != nil {
		return nil, err
	}
	defer sqlite3.Xsqlite3_free(tls, a)
	b, err := copyIn(tls, right)
	if err != nil {
		return nil, err
	}
	defer sqlite3.Xsqlite3_free(tls, b)
	pn := tls.Alloc(4)
	defer tls.Free(4)
	pp := tls.Alloc(int(unsafe.Sizeof(uintptr(0))))
	defer tls.Free(int(unsafe.Sizeof(uintptr(0))))
	*(*uintptr)(unsafe.Pointer(pp)) = 0
	if rc := sqlite3.Xsqlite3changeset_concat(tls, int32(len(left)), a, int32(len(right)), b, pn, pp); rc != sqlite3.SQLITE_OK {
		if out := *(*uintptr)(unsafe.Pointer(pp)); out != 0 {
			sqlite3.Xsqlite3_free(tls, out)
		}
		return nil, errstrForDB(tls, rc, 0, false)
	}
	return takeBuffer(tls, *(*int32)(unsafe.Pointer(pn)), *(*uintptr)(unsafe.Pointer(pp))), nil
}

func copyIn(tls *libc.TLS, data []byte) (uintptr, error) {
	if len(data) > 1<<31-1 {
		return 0, errors.New("changeset too large")
	}
	p := sqlite3.Xsqlite3_malloc64(tls, uint64(len(data)))
	if p == 0 {
		return 0, errors.New("out of memory")
	}
	copy((*libc.RawMem)(unsafe.Pointer(p))[:len(data):len(data)], data)
	return p, nil
}

func takeBuffer(tls *libc.TLS, n int32, p uintptr) []byte {
	if p == 0 {
		return nil
	}
	defer sqlite3.Xsqlite3_free(tls, p)
	if n <= 0 {
		return nil
	}
	out := make([]byte, n)
	copy(out, (*libc.RawMem)(unsafe.Pointer(p))[:n:n])
	return out
}
