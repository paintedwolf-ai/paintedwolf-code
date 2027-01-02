package workspace

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/fileclone"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
)

// stagedDir holds staged images inside the session's private directory, so
// inventory, removal and reclaim cover them. The committed quota audit,
// which reads only the top level, does not count them as committed work.
const stagedDir = "staged"

// liveStages names every staged image a running invocation holds. The
// engine owns each session folder, so this is the complete set.
var liveStages sync.Map

// Stage is one writable invocation's private image of a committed root. It
// is the actor's copy-on-write namespace: the committed image is cloned, or
// copied where the filesystem cannot clone, inside one read transaction that
// also reads the base generation. Nothing it does reaches the committed root.
type Stage struct {
	b          *broker
	entry      Entry
	id         string
	path       string
	base       int64
	fresh      bool
	size       int64
	unpin      func()
	mu         sync.Mutex
	leases     int
	opened     bool
	schema     [32]byte
	last       [32]byte
	delta      []byte
	seqChanged bool
	written    bool
	dropped    map[string]bool
	inputs     map[string]int64
	failed     bool
	closed     bool
}

// Stage creates the invocation's staged image of a writable root. A
// read-only root, a read-only broker or an Ask-mode view never stages.
func (b *broker) Stage(ctx context.Context, operand string) (shell.Staging, error) {
	if !filepath.IsAbs(operand) || strings.ContainsRune(operand, 0) || filepath.Clean(operand) != operand || filepath.Dir(operand) != b.dir {
		return nil, ErrUnavailable
	}
	e, err := b.frame.Lookup(filepath.Base(operand))
	if err != nil {
		return nil, err
	}
	if !b.disk || e.root.ReadOnly || e.Records() {
		return nil, shell.ErrReadOnlyRoot
	}
	d := b.frame.area.directory
	if err := d.finishDecided(ctx, b.frame.area.scope.Session, e.Key); err != nil {
		return nil, err
	}
	var unpin func()
	err = b.frame.Guard(ctx, []string{e.Key}, func() error {
		var err error
		unpin, err = d.pin(ctx, true)
		return err
	})
	if err != nil {
		return nil, err
	}
	st, err := d.stage(ctx, e)
	if err != nil {
		unpin()
		return nil, err
	}
	st.b, st.unpin = b, unpin
	// The copy ran outside the registry lock. Confirm the root is still
	// authorized before the invocation may use it.
	if err := b.frame.Guard(ctx, []string{e.Key}, func() error { return nil }); err != nil {
		return nil, errors.Join(err, st.Close())
	}
	return st, nil
}

func (d *Directory) stage(ctx context.Context, e Entry) (*Stage, error) {
	id, path, err := d.newImage()
	if err != nil {
		return nil, err
	}
	st := &Stage{entry: e, id: id, path: path, base: -1}
	ok := false
	defer func() {
		if !ok {
			d.releaseStaged(st.id)
			_ = d.dropImage(st.id)
		}
	}()
	if _, err := d.activation(ctx, e.Key, "ro"); err != nil {
		return nil, err
	}
	committed := filepath.Join(d.dir, e.Key+".sqlite")
	info, err := os.Lstat(committed)
	switch {
	case errors.Is(err, os.ErrNotExist):
		d.publishMu.Lock()
		err := d.settledLocked(e.Key, committed, true)
		d.publishMu.Unlock()
		if err != nil {
			return nil, err
		}
		st.fresh = true
	case err != nil || !info.Mode().IsRegular() || info.Size() == 0:
		return nil, ErrUnavailable
	default:
		if err := d.observeImage(e.Key, info); err != nil {
			return nil, err
		}
		st.base, st.size, err = d.copyCommitted(ctx, e.Key, committed, st.path, func(size int64) error {
			return d.reserveStagedCopyLocked(ctx, st.id, size)
		})
		if err != nil {
			return nil, err
		}
	}
	ok = true
	return st, nil
}

// newImage names a private image and keeps the sweep away from it until
// dropImage.
func (d *Directory) newImage() (id, path string, err error) {
	dir := filepath.Join(d.dir, stagedDir)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", "", ErrUnavailable
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return "", "", ErrUnavailable
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", err
	}
	id = hex.EncodeToString(raw[:])
	path = d.imagePath(id)
	liveStages.Store(path, true)
	return id, path, nil
}

func (d *Directory) imagePath(id string) string {
	return filepath.Join(d.dir, stagedDir, id+".sqlite")
}

func (d *Directory) dropImage(id string) error {
	path := d.imagePath(id)
	err := errors.Join(removeImage(path), removeImage(path+"-journal"))
	liveStages.Delete(path)
	return err
}

// settledLocked refuses to read a database while another change to it is being
// saved. Without a writer, the same journal is a stopped save that the next
// writer must repair. Caller holds d.publishMu.
func (d *Directory) settledLocked(key, committed string, readonly bool) error {
	err := privateSidecars(committed, readonly)
	if err != nil && d.usage.writers[key] {
		return ErrBusy
	}
	return err
}

// copyCommitted holds the publication lock so no committed write lands
// during the copy, and a SQLite read transaction so the image and its
// generation are one consistent snapshot.
func (d *Directory) copyCommitted(ctx context.Context, key, committed, image string, reserve func(size int64) error) (generation, size int64, _ error) {
	d.publishMu.Lock()
	defer d.publishMu.Unlock()
	if err := d.settledLocked(key, committed, true); err != nil {
		return 0, 0, err
	}
	uri, err := ledgerURI(committed, "ro")
	if err != nil {
		return 0, 0, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return 0, 0, ErrUnavailable
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, 0, ErrBusy
	}
	defer func() { _ = tx.Rollback() }()
	var root string
	if err := tx.QueryRowContext(ctx, "SELECT root, generation FROM howl_identity WHERE id=1").Scan(&root, &generation); locked(err) {
		return 0, 0, ErrBusy
	} else if err != nil || root != key || generation < 0 {
		return 0, 0, ErrUnavailable
	}
	committedInfo, err := os.Lstat(committed)
	if err != nil || !committedInfo.Mode().IsRegular() || committedInfo.Size() == 0 {
		return 0, 0, ErrUnavailable
	}
	if err := reserve(committedInfo.Size()); err != nil {
		return 0, 0, err
	}
	cloned, err := fileclone.Clone(committed, image)
	if err != nil {
		return 0, 0, ErrUnavailable
	}
	if !cloned {
		if err := copyImage(committed, image); err != nil {
			return 0, 0, err
		}
	}
	info, err := os.Lstat(image)
	if err != nil || !info.Mode().IsRegular() {
		return 0, 0, ErrUnavailable
	}
	return generation, info.Size(), tx.Commit()
}

// locked reports that another connection holds the file.
func locked(err error) bool {
	var refused *sqlite.Error
	return errors.As(err, &refused) && (refused.Code()&0xff == lib.SQLITE_BUSY || refused.Code()&0xff == lib.SQLITE_LOCKED)
}

func copyImage(src, dst string) error {
	// #nosec G304 -- src is the directory's own committed image under its read lock.
	in, err := os.Open(src)
	if err != nil {
		return ErrUnavailable
	}
	defer func() { _ = in.Close() }()
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(dst),
		Source:   in,
		Mode:     0o600,
		DirMode:  0o700,
		BeforeCommit: func(target fseffect.Target, _ fseffect.Result) error {
			if _, err := target.Lstat(); !errors.Is(err, os.ErrNotExist) {
				return ErrUnavailable
			}
			return nil
		},
	})
	if err != nil {
		return ErrUnavailable
	}
	return nil
}

// Lease opens one connection's view of the staged image. Multiple handles may
// lease the same staged image concurrently with independent SQLite state.
func (st *Stage) Lease(ctx context.Context) (*shell.Lease, error) {
	st.mu.Lock()
	if st.closed || st.failed {
		st.mu.Unlock()
		return nil, ErrUnavailable
	}
	st.leases++
	fresh := st.fresh && !st.opened
	st.mu.Unlock()
	b, key := st.b, st.entry.Key
	var closed atomic.Bool
	validate := func(ctx context.Context, k string) error {
		return b.frame.Guard(ctx, []string{key, k}, func() error {
			if closed.Load() {
				return ErrStale
			}
			return nil
		})
	}
	var reach *recordrelations.Reach
	if b.reach != nil {
		var err error
		reach, err = b.reach(ctx)
		if err != nil {
			return nil, err
		}
	}
	var lease *shell.Lease
	err := b.frame.Guard(ctx, []string{key}, func() error {
		source, hold, err := b.acquire(ctx, key, st.entry.root.ID)
		if err != nil || source == nil || hold == nil {
			if hold != nil {
				_ = hold.Close()
			}
			if err != nil {
				return err
			}
			return ErrUnavailable
		}
		lease = &shell.Lease{
			RootID: key, Path: st.path, Source: source, New: fresh,
			Reach:         reach,
			RecordReaders: b.recordReaders(st.entry, reach),
			Initialized: func(context.Context) error {
				st.mu.Lock()
				st.fresh = false
				st.mu.Unlock()
				return nil
			},
			Acquire:   st.acquire,
			Publish:   st.publish,
			Staged:    st.record,
			Validate:  func(ctx context.Context) error { return validate(ctx, key) },
			Authorize: validate,
		}
		lease.Close = sync.OnceValue(func() error {
			closed.Store(true)
			st.mu.Lock()
			st.leases--
			st.mu.Unlock()
			return hold.Close()
		})
		return nil
	})
	if err != nil {
		st.mu.Lock()
		st.leases--
		st.mu.Unlock()
		return nil, err
	}
	return lease, nil
}

func (st *Stage) acquire(ctx context.Context) (func(), error) {
	return st.b.frame.area.directory.acquireStaged(ctx, st.id, st.path)
}

func (st *Stage) publish(ctx context.Context, n int64, commit func() error) error {
	return st.b.frame.area.directory.publishStaged(ctx, st.id, st.path, st.baseSize(), n, commit)
}

func (st *Stage) baseSize() int64 {
	if st.fresh {
		return 0
	}
	return st.size
}

func (st *Stage) record(c shell.StagedClose) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if c.Failed {
		st.failed = true
		return ErrUnavailable
	}
	if !st.opened {
		st.opened = true
		st.schema = c.Opened
		st.last = c.Closed
	} else if c.Committed {
		st.last = c.Closed
	}
	// The connection's open transaction has rolled back, which also
	// truncates growth it made. Charge what the image now holds.
	info, err := os.Lstat(st.path)
	if err != nil || !info.Mode().IsRegular() {
		st.failed = true
		return ErrUnavailable
	}
	st.b.frame.area.directory.chargeStaged(st.id, st.entry.Key, max(info.Size()-st.baseSize(), 0))
	delta, err := sqlite.ConcatChangesets(st.delta, c.Changeset)
	if err != nil {
		var se *sqlite.Error
		if st.last != st.schema && errors.As(err, &se) && se.Code()&255 == lib.SQLITE_SCHEMA {
			delta = append(append([]byte(nil), st.delta...), c.Changeset...)
		} else {
			st.failed = true
			return err
		}
	}
	st.delta = delta
	if c.SequenceChanged {
		st.seqChanged = true
	}
	if c.Written {
		st.written = true
	}
	for id, generation := range c.Inputs {
		if st.inputs == nil {
			st.inputs = map[string]int64{}
		}
		if prior, seen := st.inputs[id]; !seen || generation > prior {
			st.inputs[id] = generation
		}
	}
	for _, name := range c.DroppedTables {
		if st.dropped == nil {
			st.dropped = map[string]bool{}
		}
		st.dropped[name] = true
	}
	return nil
}

// Path returns the staged image's private SQLite path for host publication.
func (st *Stage) Path() string { return st.path }

// Changes reports the staged change set and whether the agent-writable
// schema differs from the base. Failed recording is never reported as empty.
func (st *Stage) Changes() (shell.StagedChanges, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.failed {
		return shell.StagedChanges{}, ErrUnavailable
	}
	var dropped []string
	if len(st.dropped) > 0 {
		dropped = slices.Sorted(maps.Keys(st.dropped))
	}
	return shell.StagedChanges{
		Changeset:       append([]byte(nil), st.delta...),
		BaseSchema:      st.schema,
		SchemaChanged:   st.opened && st.last != st.schema,
		SequenceChanged: st.seqChanged,
		DroppedTables:   dropped,
		Written:         st.written,
		Generation:      st.base,
		Inputs:          maps.Clone(st.inputs),
	}, nil
}

// Close discards the staged image and returns its charge.
func (st *Stage) Close() error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return nil
	}
	if st.leases != 0 {
		return ErrBusy
	}
	st.closed = true
	d := st.b.frame.area.directory
	d.releaseStaged(st.id)
	err := d.dropImage(st.id)
	st.unpin()
	return err
}

func removeImage(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// sweepStaged removes staged images left by an earlier process. An image that a
// running invocation holds or a decided change needs is never removed.
func (d *Directory) sweepStaged(ctx context.Context) error {
	dir := d.dir
	entries, err := os.ReadDir(filepath.Join(dir, stagedDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return ErrUnavailable
	}
	var errs []error
	for _, e := range entries {
		name := e.Name()
		image := strings.TrimSuffix(name, "-journal")
		if !strings.HasSuffix(image, ".sqlite") || !e.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, stagedDir, image)
		if _, live := liveStages.Load(path); live {
			continue
		}
		needed, err := d.needed(ctx, strings.TrimSuffix(image, ".sqlite"))
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		if needed {
			continue
		}
		errs = append(errs, removeImage(filepath.Join(dir, stagedDir, name)))
	}
	return errors.Join(errs...)
}
