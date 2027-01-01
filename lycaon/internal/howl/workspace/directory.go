package workspace

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	_ "modernc.org/sqlite"
)

const ledgerName = "bindings.sqlite"

// openLedger opens the saved ledger once no write is unfinished. A folder
// without one answers fs.ErrNotExist. A caller that writes holds the claim.
func openLedger(ctx context.Context, dir string, mode string) (*sql.DB, error) {
	saved, err := savedLedger(ctx, dir, mode != "ro")
	if err != nil {
		return nil, err
	}
	if !saved {
		return nil, os.ErrNotExist
	}
	uri, err := ledgerURI(filepath.Join(dir, ledgerName), mode)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := recognizeLedgerLayout(ctx, db, "main"); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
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
	db, err := openLedger(ctx, dir, "ro")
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
//
// Locks are taken in one order: a database's writer, the project's folder lock
// (Registry), publishMu, mu, turn. A writer and SQLite's own locks are never
// waited for: a database or ledger in use answers ErrBusy. So an edit request
// that holds its database may ask the ledger, and nothing that holds the
// ledger waits for a database.
type Directory struct {
	turn         sync.Mutex // one ledger operation of this engine at a time
	images       map[string]os.FileInfo
	deciding     sync.Map
	publishMu    sync.Mutex
	usage        diskUsage
	observers    map[string]map[*observer]bool
	committed    func(Commit)
	project      string // of the chat this directory belongs to, once one was captured
	mu           sync.Mutex
	ledgerMu     sync.Mutex
	dir          string
	create       func() error
	info, stored os.FileInfo
	ledger       *Ledger
	syntax       *graph.Cache
	digests      *DigestCache
	holds        int
	closed       bool
	releaseErr   error
	decisions    Decisions
}

func NewDirectory(dir string, create func() error) *Directory {
	return &Directory{dir: dir, create: create}
}

// Decisions knows the changes that are decided and not in their databases yet.
type Decisions interface {
	// Waiting reports whether a decided change still needs image.
	Waiting(ctx context.Context, image string) (bool, error)
	// Finish places the decided changes to database key of sessionID.
	Finish(ctx context.Context, sessionID, key string, databases Placer) error
}

// Placer puts prepared images in place once their program is gone.
type Placer interface {
	PlaceDecided(ctx context.Context, image shell.PreparedImage) error
	DropImage(image shell.PreparedImage) error
}

// Decide makes d finish decided changes before it opens a database. It must be
// called before the first use of d.
func (d *Directory) Decide(decisions Decisions) { d.decisions = decisions }

// needed reports whether a decided change still needs image.
func (d *Directory) needed(ctx context.Context, image string) (bool, error) {
	if d.decisions == nil {
		return false, nil
	}
	return d.decisions.Waiting(ctx, image)
}

func (d *Directory) finishDecided(ctx context.Context, sessionID, key string) error {
	if d.decisions == nil {
		return nil
	}
	return d.decisions.Finish(ctx, sessionID, key, d)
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
	d.publishMu.Lock()
	d.project = scope.Project
	d.publishMu.Unlock()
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
	saved := false
	if info != nil {
		if err := d.inTurn(ctx, "ro", func() (err error) { saved, err = savedLedger(ctx, d.dir, false); return err }); err != nil {
			return err
		}
		// A leftover that cannot be removed yet is retried on the next open.
		// It never blocks committed work.
		_ = d.sweepStaged(ctx)
	}
	d.info = info
	db, err := memoryDB()
	if err != nil {
		return err
	}
	defer func() {
		if d.ledger == nil {
			_ = db.Close()
		}
	}()
	l, err := OpenLedger(ctx, db)
	if err != nil {
		return err
	}
	if saved {
		if err := d.transfer(ctx, db, true); err != nil {
			return err
		}
		if d.stored, err = os.Lstat(filepath.Join(d.dir, ledgerName)); err != nil {
			return err
		}
	}
	d.ledger = l
	return nil
}

// Only the spelling ledger is projected in memory. Activation records always
// come from the authoritative backing store at the time of a managed open.
func (d *Directory) transfer(ctx context.Context, db *sql.DB, load bool) error {
	mode, to, from := "rw", "durable", "main"
	if load {
		mode, to, from = "ro", from, to
	}
	return d.inTurn(ctx, mode, func() error { return d.copyNames(ctx, db, mode, to, from) })
}

func (d *Directory) copyNames(ctx context.Context, db *sql.DB, mode, to, from string) (result error) {
	if saved, err := savedLedger(ctx, d.dir, mode != "ro"); err != nil {
		return err
	} else if !saved {
		return unreadable("missing ledger")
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
	if err := recognizeLedgerLayout(ctx, tx, "durable"); err != nil {
		return err
	}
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
	path := filepath.Join(d.dir, ledgerName)
	if err := d.validLocked(); err != nil {
		return nil, Unreadable(fmt.Errorf("%s: %w", path, err))
	}
	if write {
		if d.info == nil {
			if d.create == nil {
				return nil, ErrUnavailable
			}
			// The folder, like the ledger below, can be there although its
			// creation reports a failure.
			created := d.create()
			info, err := os.Lstat(d.dir)
			if err == nil && info.IsDir() {
				d.info = info
			}
			if created != nil || err != nil {
				return nil, Unreadable(fmt.Errorf("%s: %w", path, cmp.Or(created, err)))
			}
			if d.info == nil {
				return nil, Unreadable(fmt.Errorf("%s: database folder is not a directory", path))
			}
		}
		if d.stored == nil {
			created := d.inTurn(ctx, "rw", func() error { return createLedger(ctx, d.dir) })
			stored, err := os.Lstat(path)
			if err == nil && privateFile(path, stored) {
				d.stored = stored
			}
			if created != nil || err != nil {
				return nil, Unreadable(fmt.Errorf("%s: %w", path, cmp.Or(created, err)))
			}
		}
		if err := d.transfer(ctx, d.ledger.db, false); err != nil {
			return nil, Unreadable(fmt.Errorf("%s: %w", path, err))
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
	if d.digests != nil {
		d.digests.Close()
		d.digests = nil
	}
	if d.syntax != nil {
		d.releaseErr = d.syntax.Close()
		d.syntax = nil
	}
	if d.ledger != nil {
		d.releaseErr = errors.Join(d.releaseErr, d.ledger.db.Close())
		d.ledger = nil
	}
}

// inTurn runs one operation on the saved ledger. Operations of this engine
// take turns, so none meets another's journal, and a write waits for a copy.
func (d *Directory) inTurn(ctx context.Context, mode string, use func() error) error {
	d.turn.Lock()
	defer d.turn.Unlock()
	if mode != "ro" {
		free, err := claimWrite(ctx, filepath.Join(d.dir, ledgerName))
		if err != nil {
			return err
		}
		defer free()
	}
	return use()
}

// useLedger opens the saved ledger for one operation.
func (d *Directory) useLedger(ctx context.Context, mode string, use func(*sql.DB) error) error {
	return d.inTurn(ctx, mode, func() (err error) {
		db, err := openLedger(ctx, d.dir, mode)
		if err != nil {
			return Unreadable(err)
		}
		defer func() { err = errors.Join(err, Unreadable(db.Close())) }()
		return Unreadable(use(db))
	})
}

// savedLedger reports whether a chat's folder holds a ledger, after it settled
// a write that did not finish. The ledger is created whole before the first
// database, so an empty one is damage, and beside a database a missing one is
// a loss. A caller that holds the ledger's claim says so.
func savedLedger(ctx context.Context, dir string, claimed bool) (bool, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return false, unreadable("invalid database folder")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, unreadable("database folder is not a directory")
	}
	path := filepath.Join(dir, ledgerName)
	settle := settleUnclaimed
	if claimed {
		settle = settleJournal
	}
	if err := settle(ctx, path); err != nil {
		return false, err
	}
	info, err = os.Lstat(path)
	if err == nil {
		if !privateFile(path, info) {
			return false, unreadable("ledger is not a private file")
		}
		if info.Size() == 0 {
			return false, corrupt("empty ledger")
		}
		return true, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".sqlite" {
			return false, unreadable("missing ledger")
		}
	}
	return false, nil
}

// createLedger publishes an empty ledger in one step, so that the file is
// complete whenever it exists.
func createLedger(ctx context.Context, dir string) error {
	db, err := memoryDB()
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if _, err := OpenLedger(ctx, db); err != nil {
		return err
	}
	content, err := sqlconn.Serialize(ctx, db)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: dir, Rel: ledgerName},
		Source:   bytes.NewReader(content), Mode: 0o600,
		BeforeCommit: func(fseffect.Target, fseffect.Result) error {
			saved, err := savedLedger(ctx, dir, true)
			if err == nil && saved {
				err = unreadable("database folder was replaced")
			}
			return err
		},
	})
	return err
}

func memoryDB() (*sql.DB, error) {
	db, err := sql.Open("sqlite", ":memory:?_pragma=trusted_schema(0)&_pragma=temp_store(2)")
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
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

// DigestCache retains file observations and digests across commands in the same
// session, charged to the same retained account as syntax. Closing the directory
// drains it.
func (f *Frame) DigestCache(retained relation.Budget) (*DigestCache, error) {
	if f == nil || f.area == nil || f.area.directory == nil || retained == nil {
		return nil, ErrUnavailable
	}
	d := f.area.directory
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, errClosed
	}
	if d.digests == nil {
		d.digests = NewDigestCache(retained)
	}
	return d.digests, nil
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
