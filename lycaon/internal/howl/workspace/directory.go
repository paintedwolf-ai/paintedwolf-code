package workspace

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	_ "modernc.org/sqlite"
)

const ledgerName = "bindings.sqlite"

func privateDB(dir string, mode string) (*sql.DB, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil, unreadable("invalid database folder")
	}
	path := filepath.Join(dir, ledgerName)
	uri, err := ledgerURI(path, mode)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, unreadable("database folder is not a directory")
	}
	if err := checkLedger(dir); err != nil {
		return nil, err
	}
	file, err := os.Lstat(path)
	if err != nil && (mode != "rwc" || !errors.Is(err, os.ErrNotExist)) {
		return nil, err
	}
	if err == nil && !file.Mode().IsRegular() {
		return nil, unreadable("ledger is not a file")
	}
	db, err := sql.Open("sqlite", uri)
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}
func ledgerURI(path, mode string) (string, error) {
	uri, err := sqlconn.FileURI(path)
	if err != nil {
		return "", err
	}
	uri.RawQuery = "mode=" + mode + "&cache=private&_pragma=trusted_schema(0)&_pragma=busy_timeout(0)"
	return uri.String(), nil
}

// RestoreDirectory returns an established namespace, or no reservation for an unused folder.
func RestoreDirectory(ctx context.Context, dir, project, session string) (string, error) {
	db, err := privateDB(dir, "ro")
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = db.Close() }()
	name, err := ReadNamespace(ctx, db, project, session)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

// Directory owns one session's name map and lease count. The map starts in
// memory. Querying and discovery never allocate a private file or directory.
type Directory struct {
	images       map[string]os.FileInfo
	writes       writeQueue
	deciding     sync.Map
	publishMu    sync.Mutex
	usage        diskUsage
	mu           sync.Mutex
	dir          string
	create       func() error
	info, stored os.FileInfo
	ledger       *Ledger
	syntax       *graph.Cache
	holds        int
	closed       bool
	releaseErr   error
}

func NewDirectory(dir string, create func() error) *Directory {
	return &Directory{dir: dir, create: create}
}

func (d *Directory) Capture(ctx context.Context, r Registry, scope Scope) (*Frame, error) {
	d.mu.Lock()
	err := d.open(ctx)
	l := d.ledger
	d.mu.Unlock()
	if err != nil {
		return nil, Unreadable(err)
	}
	a, err := New(r, l, scope)
	if err != nil {
		return nil, err
	}
	a.directory = d
	return a.Capture(ctx)
}

func (d *Directory) open(ctx context.Context) error {
	if d.closed || !filepath.IsAbs(d.dir) || filepath.Clean(d.dir) != d.dir {
		return errClosed
	}
	if d.ledger != nil {
		return nil
	}
	info, err := os.Lstat(d.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if info != nil && !info.IsDir() {
		return unreadable("database folder is not a directory")
	}
	if info != nil {
		if err := checkLedger(d.dir); err != nil {
			return err
		}
	}
	d.info = info
	db, err := sql.Open("sqlite", ":memory:?_pragma=trusted_schema(0)&_pragma=temp_store(2)")
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	defer func() {
		if d.ledger == nil {
			_ = db.Close()
		}
	}()
	l, err := OpenLedger(ctx, db)
	if err != nil {
		return err
	}
	stored, err := os.Lstat(filepath.Join(d.dir, ledgerName))
	if err == nil {
		if !stored.Mode().IsRegular() || stored.Size() == 0 {
			return corrupt("empty ledger")
		}
		if err := d.transfer(ctx, db, true); err != nil {
			return err
		}
		d.stored = stored
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	d.ledger = l
	return nil
}

// Only the spelling ledger is projected in memory. Activation records always
// come from the authoritative backing store at the time of a managed open.
func (d *Directory) transfer(ctx context.Context, db *sql.DB, load bool) (result error) {
	if err := checkLedger(d.dir); err != nil {
		return err
	}
	mode, to, from := "rw", "durable", "main"
	if load {
		mode, to, from = "ro", from, to
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	path := filepath.Join(d.dir, ledgerName)
	uri, err := ledgerURI(path, mode)
	if err != nil {
		return err
	}
	if err := sqlconn.Change(ctx, conn, "ATTACH DATABASE ? AS durable", uri); err != nil {
		return err
	}
	defer func() {
		if err := sqlconn.Change(context.WithoutCancel(ctx), conn, "DETACH DATABASE durable"); err != nil {
			d.closed = true
			_ = conn.Close()
			_ = db.Close()
			result = Unreadable(err)
		}
	}()
	// A canceled transaction is rolled back by a goroutine of database/sql, which
	// the detach can outrun. This one ends here; its statements can be canceled.
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, table := range []string{"namespaces", "generations", "reservations", "incarnations"} {
		// Both schema copies are created by OpenLedger. Compare every column
		// against the indexed destination and transfer only new or changed rows.
		// Replacing unchanged rows would advance SQLite's file-change counter
		// on every write-capable lease, even one that only runs a SELECT.
		src, dst := from+"."+table, to+"."+table
		// #nosec G202 -- Both schema names and all four table names come from the closed ledger list above.
		q := "INSERT OR REPLACE INTO " + dst + " SELECT incoming.* FROM " + src + " AS incoming NATURAL LEFT JOIN " + dst + " AS current WHERE current.scope IS NULL"
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// errClosed reports a folder whose host stopped serving it. The databases it
// holds still exist, so it is never an answer about the caller.
var errClosed = unreadable("session databases are closed")

func (d *Directory) validLocked() error {
	if d.closed {
		return errClosed
	}
	for path, expected := range map[string]os.FileInfo{d.dir: d.info, filepath.Join(d.dir, ledgerName): d.stored} {
		current, err := os.Lstat(path)
		if expected == nil && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if expected == nil || !os.SameFile(expected, current) || path != d.dir && !privateFile(path, current) {
			return unreadable("database folder was replaced")
		}
	}
	return nil
}
func (d *Directory) persisted() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.stored != nil }

func (d *Directory) pin(ctx context.Context, write bool) (func(), error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.validLocked(); err != nil {
		return nil, Unreadable(err)
	}
	if write {
		if d.info == nil {
			if d.create == nil {
				return nil, ErrUnavailable
			}
			if err := d.create(); err != nil {
				return nil, Unreadable(err)
			}
			info, err := os.Lstat(d.dir)
			if err != nil {
				return nil, Unreadable(err)
			}
			if !info.IsDir() {
				return nil, unreadable("database folder is not a directory")
			}
			d.info = info
		}
		free, err := claimWrite(ctx, filepath.Join(d.dir, ledgerName))
		if err != nil {
			return nil, err
		}
		defer free()
		if d.stored == nil {
			db, err := privateDB(d.dir, "rwc")
			if err != nil {
				return nil, Unreadable(err)
			}
			_, err = OpenLedger(ctx, db)
			if err := errors.Join(err, db.Close()); err != nil {
				return nil, Unreadable(err)
			}
			d.stored, err = os.Lstat(filepath.Join(d.dir, ledgerName))
			if err != nil {
				return nil, Unreadable(err)
			}
		}
		if err := d.transfer(ctx, d.ledger.db, false); err != nil {
			return nil, Unreadable(err)
		}
	}
	d.holds++
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.holds--
		if d.closed && d.holds == 0 {
			d.releaseLocked()
		}
	}, nil
}

// Close is a nonblocking lifecycle barrier. A denied clear can retry after
// actual resource release, without waiting on a user or a pipe.
func (d *Directory) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.holds != 0 {
		return ErrBusy
	}
	d.closed = true
	d.releaseLocked()
	return d.releaseErr
}

// Retire rejects further work immediately. Existing leases keep their resources
// until the last release. Only a successful Close permits removing backing files.
func (d *Directory) Retire() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	if d.holds != 0 {
		return nil
	}
	d.releaseLocked()
	return d.releaseErr
}

// sql.DB.Close consumes the pool even when a driver reports failure. Keep
// that result for later retirement and clear barriers, including release
// triggered asynchronously by the final holder.
func (d *Directory) releaseLocked() {
	if d.syntax != nil {
		d.releaseErr = d.syntax.Close()
		d.syntax = nil
	}
	if d.ledger != nil {
		d.releaseErr = errors.Join(d.releaseErr, d.ledger.db.Close())
		d.ledger = nil
	}
}

// A missing ledger is only a fresh session if the private area is empty.
// Recovery and sidecar handling must never be implicit in a read operation.
func checkLedger(dir string) error {
	path := filepath.Join(dir, ledgerName)
	for _, suffix := range enginepaths.SQLiteSidecarSuffixes() {
		if _, err := os.Lstat(path + suffix); err == nil {
			return unreadable("unfinished ledger write")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	info, err := os.Lstat(path)
	if err == nil {
		if !privateFile(path, info) {
			return unreadable("ledger is not a private file")
		}
		if info.Size() == 0 {
			return corrupt("empty ledger")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return unreadable("missing ledger")
	}
	return nil
}

// SyntaxCache retains syntax by immutable file digest, actor and read scope,
// never a live source or query result. Closing the owning directory drains it.
func (f *Frame) SyntaxCache(retained relation.Budget) (*graph.Cache, error) {
	if f == nil || f.area == nil || f.area.directory == nil || retained == nil {
		return nil, ErrUnavailable
	}
	d := f.area.directory
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, errClosed
	}
	if d.syntax == nil {
		d.syntax = graph.NewCacheWithBudget(retained)
	}
	return d.syntax, nil
}

// Protects classifies backing paths without exposing their identity to the
// evaluator. All siblings under the host's dedicated sessions directory are
// private, including staging, retired entries and SQLite sidecars.
func (f *Frame) Protects(path string) bool {
	if f == nil || f.area.directory == nil || !filepath.IsAbs(path) {
		return false
	}
	parent := filepath.Dir(f.area.directory.dir)
	if parent == filepath.Dir(parent) {
		return true
	}
	under := func(value string) bool {
		return strings.EqualFold(value, parent) || len(value) > len(parent) && value[len(parent)] == filepath.Separator && strings.EqualFold(value[:len(parent)], parent)
	}
	return under(path) || under(filepath.Clean(path))
}
