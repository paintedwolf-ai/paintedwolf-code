package workspace

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// OpenSource must only pin a lazy source. Parsing and registry lookups must
// wait until after the guarded lease acquisition.
type OpenSource func(ctx context.Context, key, rootID string) (relation.Source, io.Closer, error)

type broker struct {
	frame   *Frame
	acquire OpenSource
	dir     string
	disk    bool
	reach   func(context.Context) (*recordrelations.Reach, error)
	readers func(Entry, *recordrelations.Reach) *recordrelations.Readers
}

// BindRecords returns the stored broker with reach and record readers on every
// lease it opens. reach is called per opened lease so rule changes take effect
// on the next connection. readers sees that reach, and the entry, so a root
// relation is bound by its logical root and never by its storage key.
func BindRecords(stored shell.Broker, reach func(context.Context) (*recordrelations.Reach, error), readers func(Entry, *recordrelations.Reach) *recordrelations.Readers) (shell.Broker, error) {
	b, ok := stored.(*broker)
	if !ok || b == nil || reach == nil || readers == nil {
		return nil, ErrUnavailable
	}
	bound := *b
	bound.reach, bound.readers = reach, readers
	return &bound, nil
}

func (b *broker) Guard(ctx context.Context, roots []string, fn func() error) error {
	return b.frame.Guard(ctx, roots, fn)
}

func (b *broker) recordReaders(e Entry, reach *recordrelations.Reach) *recordrelations.Readers {
	if b.readers == nil {
		return nil
	}
	return b.readers(e, reach)
}

// StoredBroker exposes a synthetic directory to SQLite and keeps the backing
// files outside that directory and all ordinary command mounts.
func (f *Frame) StoredBroker(dir string, allowDisk bool, source OpenSource) (shell.Broker, error) {
	if f == nil || f.area.directory == nil || source == nil || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == f.area.directory.dir {
		return nil, ErrUnavailable
	}
	return &broker{frame: f, acquire: source, dir: dir, disk: allowDisk}, nil
}

// ManagedName is the one decision of whether an address names a database: the
// namespace, one separator and one plain name. The namespace is spelled as its
// variable, its label or the virtual directory both stand for, so an address
// means the same in a command, in SQL and in Python.
func ManagedName(namespace, address string) (string, error) {
	rest := address[len(filepath.VolumeName(address)):]
	if len(rest) > 1 && (rest[0] == '/' || rest[0] == filepath.Separator) && rest[1] == '@' {
		rest = rest[1:]
	}
	if len(rest) <= len(namespace)+1 || rest[0] != '@' && rest[0] != '$' || !strings.EqualFold(rest[1:len(namespace)+1], namespace) {
		return "", shell.ErrUnmanagedOperand
	}
	name := rest[len(namespace)+1:]
	if len(name) < 2 || name[0] != '/' && name[0] != filepath.Separator {
		return "", shell.ErrUnmanagedOperand
	}
	name = name[1:]
	if name == "." || name == ".." || strings.ContainsAny(name, "/\x00") || strings.ContainsRune(name, filepath.Separator) {
		return "", shell.ErrUnmanagedOperand
	}
	return name, nil
}

// A closed lease says nothing about the caller's access.
var errLeaseClosed = unreadable("lease is closed")

func (b *broker) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	// The broker may serve the namespace under a directory of its own.
	if rest, ok := strings.CutPrefix(operand, b.dir); ok {
		operand = "@" + b.frame.Namespace() + rest
	}
	name, err := ManagedName(b.frame.Namespace(), operand)
	if err != nil {
		return nil, err
	}
	e, err := b.frame.Lookup(name)
	if err != nil {
		return nil, err
	}
	if e.records {
		return b.openRecords(ctx, e)
	}
	if err := b.frame.area.directory.finishDecided(ctx, b.frame.area.scope.Session, e.Key); err != nil {
		return nil, err
	}
	var reach *recordrelations.Reach
	if b.reach != nil {
		reach, err = b.reach(ctx)
		if err != nil {
			return nil, err
		}
	}
	var lease *shell.Lease
	var closed atomic.Bool
	validate := func(ctx context.Context, key string) error {
		return b.frame.Guard(ctx, []string{e.Key, key}, func() error {
			if closed.Load() {
				return errLeaseClosed
			}
			return nil
		})
	}
	err = b.frame.Guard(ctx, []string{e.Key}, func() error {
		ro := readonly || e.root.ReadOnly
		candidate := &shell.Lease{RootID: e.Key, ReadOnly: ro || !b.disk, Validate: func(ctx context.Context) error { return validate(ctx, e.Key) }, Authorize: validate}
		unpin, err := b.frame.area.directory.pin(ctx, !candidate.ReadOnly)
		if err != nil {
			return err
		}
		done, err := b.activate(ctx, candidate, e)
		if err != nil {
			unpin()
			return err
		}
		release := func() { done(); unpin() }
		source, hold, err := b.acquire(ctx, e.Key, e.root.ID)
		if err != nil || source == nil || hold == nil {
			release()
			if hold != nil {
				_ = hold.Close()
			}
			if err != nil {
				return Unreadable(err)
			}
			return ErrUnavailable
		}
		lease = candidate
		lease.Source = source
		lease.Reach = reach
		lease.RecordReaders = b.recordReaders(e, reach)
		lease.Close = sync.OnceValue(func() error { closed.Store(true); defer release(); return hold.Close() })
		return nil
	})
	if err != nil {
		if lease != nil {
			_ = lease.Close()
		}
		return nil, err
	}
	if lease == nil {
		return nil, unreadable("registry returned no inventory")
	}
	return lease, nil
}

// openRecords never touches session storage. The lease is memory only and
// read-only, so the connection can hold TEMP objects and nothing else.
func (b *broker) openRecords(ctx context.Context, e Entry) (*shell.Lease, error) {
	var reach *recordrelations.Reach
	if b.reach != nil {
		var err error
		reach, err = b.reach(ctx)
		if err != nil {
			return nil, err
		}
	}
	var closed atomic.Bool
	validate := func(ctx context.Context, key string) error {
		return b.frame.Guard(ctx, []string{e.Key, key}, func() error {
			if closed.Load() {
				return errLeaseClosed
			}
			return nil
		})
	}
	var lease *shell.Lease
	err := b.frame.Guard(ctx, []string{e.Key}, func() error {
		unpin, err := b.frame.area.directory.pin(ctx, false)
		if err != nil {
			return err
		}
		lease = &shell.Lease{RootID: e.Key, ReadOnly: true, New: true, Memory: true, Records: true, Reach: reach, RecordReaders: b.recordReaders(e, reach),
			Validate: func(ctx context.Context) error { return validate(ctx, e.Key) }, Authorize: validate,
			Close: sync.OnceValue(func() error { closed.Store(true); unpin(); return nil })}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return lease, nil
}

// The engine owns each session folder exclusively. A pending marker survives
// process death; the next lease validates a completed but unacknowledged file
// before recording success. A ready lease never grants creation authority.
var initializing sync.Map

func (b *broker) activate(ctx context.Context, l *shell.Lease, e Entry) (func(), error) {
	key := e.Key
	if !l.ReadOnly {
		l.Acquire = func(ctx context.Context) (func(), error) {
			return b.frame.area.directory.write(ctx, e, b.frame.area.scope.Project)
		}
		l.Publish = func(ctx context.Context, n int64, commit func() error) error {
			return b.frame.area.directory.publish(ctx, key, n, commit)
		}
	}
	path := filepath.Join(b.frame.area.directory.dir, key+".sqlite")
	if l.ReadOnly {
		if !b.frame.area.directory.persisted() {
			if _, err := os.Lstat(path); err == nil {
				return nil, corrupt("database without a ledger")
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, Unreadable(err)
			}
			l.Memory = true
			l.New = true
			return func() {}, nil
		}
	}
	d := b.frame.area.directory
	known, ready := true, false
	err := d.useLedger(ctx, "ro", func(db *sql.DB) error {
		err := db.QueryRowContext(ctx, "SELECT ready FROM activations WHERE database_key=?", key).Scan(&ready)
		if errors.Is(err, sql.ErrNoRows) {
			known, err = false, nil
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if known && !ready && l.ReadOnly {
		// Nothing was saved before the database was recorded as ready.
		l.Memory, l.New = true, true
		return func() {}, nil
	}
	if err := d.settleImage(ctx, key); err != nil {
		return nil, err
	}
	info, statErr := os.Lstat(path)
	missing := errors.Is(statErr, os.ErrNotExist)
	if !missing && statErr != nil {
		return nil, Unreadable(statErr)
	}
	if !missing && (!info.Mode().IsRegular() || info.Size() == 0 && ready) {
		return nil, corrupt("empty database")
	}
	if !known {
		if !missing {
			return nil, corrupt("database without an activation record")
		}
		if l.ReadOnly {
			l.Memory, l.New = true, true
			return func() {}, nil
		}
		if err := d.useLedger(ctx, "rw", func(db *sql.DB) error {
			_, err := db.ExecContext(ctx, "INSERT INTO activations VALUES(?,0)", key)
			return err
		}); err != nil {
			return nil, err
		}
	}
	l.Path = path
	if !missing {
		if err := d.observeImage(key, info); err != nil {
			return nil, err
		}
	}
	if ready {
		if missing {
			return nil, corrupt("missing database")
		}
		return func() {}, nil
	}
	if _, busy := initializing.LoadOrStore(path, true); busy {
		return nil, ErrBusy
	}
	l.New = true
	l.Initialized = func(ctx context.Context) error {
		return b.frame.Guard(ctx, []string{key}, func() error {
			info, err := os.Lstat(path)
			if err != nil {
				return Unreadable(err)
			}
			if !info.Mode().IsRegular() || info.Size() == 0 {
				return corrupt("empty database")
			}
			if err := d.observeImage(key, info); err != nil {
				return err
			}
			return d.useLedger(ctx, "rw", func(db *sql.DB) error {
				result, err := db.ExecContext(ctx, "UPDATE activations SET ready=1 WHERE database_key=?", key)
				if err != nil {
					return err
				}
				if n, err := result.RowsAffected(); err != nil {
					return err
				} else if n != 1 {
					return corrupt("missing activation record")
				}
				return nil
			})
		})
	}
	return func() { initializing.Delete(path) }, nil
}

// activation reports whether a database file is ready.
func (d *Directory) activation(ctx context.Context, key, mode string) (ready bool, err error) {
	err = d.useLedger(ctx, mode, func(db *sql.DB) error {
		qErr := db.QueryRowContext(ctx, "SELECT ready FROM activations WHERE database_key=?", key).Scan(&ready)
		if errors.Is(qErr, sql.ErrNoRows) {
			return nil
		}
		if qErr != nil {
			return qErr
		}
		return nil
	})
	return ready, err
}

// announce records that a database will get its file. Until activated confirms
// the file, the database reads as empty.
func (d *Directory) announce(ctx context.Context, key string) error {
	_, err := d.changeLedger(ctx, "INSERT INTO activations VALUES(?,0) ON CONFLICT(database_key) DO NOTHING", key)
	return err
}

func (d *Directory) activated(ctx context.Context, key string) error {
	n, err := d.changeLedger(ctx, "UPDATE activations SET ready=1 WHERE database_key=?", key)
	if err == nil && n != 1 {
		return ErrUnavailable
	}
	return err
}

func (d *Directory) changeLedger(ctx context.Context, change, key string) (int64, error) {
	var rows int64
	err := d.useLedger(ctx, "rw", func(db *sql.DB) error {
		result, err := db.ExecContext(ctx, change, key)
		if err != nil {
			return ErrUnavailable
		}
		rows, err = result.RowsAffected()
		return err
	})
	return rows, err
}
