package workspace

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"modernc.org/sqlite"
)

// held saves what one program changed in several databases. The changes are
// first imported into prepared images, where they can still fail. Placing an
// image only copies pages into a file that nobody else can lock any more.
type held struct {
	b         *broker
	databases []*heldDatabase
}

type heldDatabase struct {
	entry Entry
	stage *Stage
	image shell.PreparedImage
	size  int64
	live  *liveFile
	free  []func()
}

// Hold takes the writers in the order of their keys, the order every holder of
// several writers uses, and prepares an image of each database.
func (b *broker) Hold(ctx context.Context, stages []shell.Staging) (_ shell.Held, err error) {
	h := &held{b: b}
	defer func() {
		if err != nil {
			h.Release(ctx)
		}
	}()
	for _, staging := range stages {
		st, ok := staging.(*Stage)
		if !ok || st.b.frame != b.frame {
			return nil, ErrUnavailable
		}
		h.databases = append(h.databases, &heldDatabase{entry: st.entry, stage: st})
	}
	slices.SortFunc(h.databases, func(x, y *heldDatabase) int { return cmp.Compare(x.entry.Key, y.entry.Key) })
	var reserved int64
	for _, db := range h.databases {
		if err := h.take(ctx, db, &reserved); err != nil {
			return nil, err
		}
	}
	return h, nil
}

func (h *held) take(ctx context.Context, db *heldDatabase, reserved *int64) error {
	d, key := h.b.frame.area.directory, db.entry.Key
	free, err := d.acquireHeld(ctx, key, reserved)
	if err != nil {
		return err
	}
	db.free = append(db.free, free)
	id, path, err := d.newImage()
	if err != nil {
		return err
	}
	db.image = shell.PreparedImage{RootID: key, Image: id, Prior: -1}
	committed := d.committedPath(key)
	info, err := os.Lstat(committed)
	if err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		if err := d.observeImage(key, info); err != nil {
			return err
		}
		db.image.Prior, db.size, err = d.copyCommitted(ctx, key, committed, path, func(int64) error { return nil })
		return err
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return ErrUnavailable
	}
	if _, busy := initializing.LoadOrStore(committed, true); busy {
		return ErrBusy
	}
	db.free = append(db.free, func() { initializing.Delete(committed) })
	if ready, err := d.activation(ctx, key, "ro"); err != nil || ready {
		return ErrUnavailable // A database that had a file has lost it.
	}
	return d.announce(ctx, key)
}

func (h *held) Guard(ctx context.Context, keys []string, publish func() error) error {
	return h.b.Guard(ctx, keys, publish)
}

// Open leases the prepared image of a held database.
func (h *held) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	i := slices.IndexFunc(h.databases, func(db *heldDatabase) bool {
		return operand == filepath.Join(h.b.dir, db.entry.Name)
	})
	if i < 0 || readonly {
		return nil, ErrUnavailable
	}
	db, d := h.databases[i], h.b.frame.area.directory
	key := db.entry.Key
	var closed atomic.Bool
	validate := func(ctx context.Context, other string) error {
		return h.b.frame.Guard(ctx, []string{key, other}, func() error {
			if closed.Load() {
				return ErrStale
			}
			return nil
		})
	}
	source, hold, err := h.b.acquire(ctx, key, db.entry.root.ID)
	if err == nil && (source == nil || hold == nil) {
		err = ErrUnavailable
	}
	if err != nil {
		if hold != nil {
			_ = hold.Close()
		}
		return nil, err
	}
	return &shell.Lease{
		RootID: key, Path: d.imagePath(db.image.Image), Source: source, New: db.image.Prior < 0,
		Initialized: func(context.Context) error { return nil },
		Acquire:     func(ctx context.Context) (func(), error) { return func() {}, ctx.Err() },
		Publish: func(ctx context.Context, n int64, commit func() error) error {
			return d.publishPrepared(ctx, db, n, commit)
		},
		Validate:  func(ctx context.Context) error { return validate(ctx, key) },
		Authorize: validate,
		Close:     sync.OnceValue(func() error { closed.Store(true); return hold.Close() }),
	}, nil
}

// publishPrepared commits to a prepared image if the session limit admits the
// database at that size. The stage stays charged for the growth until the image
// is in place.
func (d *Directory) publishPrepared(ctx context.Context, db *heldDatabase, n int64, commit func() error) error {
	d.publishMu.Lock()
	defer d.publishMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	u := &d.usage
	if !u.writers[db.entry.Key] || u.files == nil || commit == nil {
		return ErrUnavailable
	}
	if !u.fits(db.entry.Key, n) {
		return shell.ErrQuota
	}
	if err := privateSidecars(d.imagePath(db.image.Image), false); err != nil {
		return err
	}
	if err := commit(); err != nil {
		return err
	}
	if growth := n - u.files[db.entry.Key]; growth > u.staged[db.stage.id] {
		u.chargeStaged(db.stage.id, db.entry.Key, growth)
	}
	return nil
}

// Seal locks the files of the databases against every other connection. A
// reader that is still open keeps its database, and nothing is saved.
// operations name the commit of each image, by database key.
func (h *held) Seal(ctx context.Context, operations map[string]string) ([]shell.PreparedImage, error) {
	d := h.b.frame.area.directory
	images := make([]shell.PreparedImage, 0, len(h.databases))
	for _, db := range h.databases {
		if db.image.Operation = operations[db.entry.Key]; db.image.Operation == "" {
			return nil, ErrUnavailable
		}
		if db.image.Prior >= 0 {
			live, err := d.seize(ctx, db.entry.Key, "rw")
			if err != nil {
				return nil, err
			}
			db.live = live
		}
		images = append(images, db.image)
	}
	return images, nil
}

func (h *held) Place(ctx context.Context, image shell.PreparedImage) error {
	i := slices.IndexFunc(h.databases, func(db *heldDatabase) bool { return db.image == image })
	if i < 0 {
		return ErrUnavailable
	}
	db, d := h.databases[i], h.b.frame.area.directory
	if db.live == nil {
		live, err := d.seize(ctx, image.RootID, "rwc")
		if err != nil {
			return err
		}
		db.live = live
	}
	return d.place(ctx, db.live, image)
}

func (h *held) Release(ctx context.Context) {
	d := h.b.frame.area.directory
	for _, db := range slices.Backward(h.databases) {
		db.live.close(ctx)
		if db.image.Image != "" {
			// A copy that nobody can tell about is removed when the directory opens next.
			if needed, err := d.needed(context.WithoutCancel(ctx), db.image.Image); needed || err != nil {
				liveStages.Delete(d.imagePath(db.image.Image))
			} else {
				_ = d.dropImage(db.image.Image)
			}
		}
		for _, free := range slices.Backward(db.free) {
			free()
		}
		db.free = nil
	}
	h.databases = nil
}

// PlaceDecided places an image whose program is gone. It returns
// shell.ErrReplaced when the change can never be placed.
func (d *Directory) PlaceDecided(ctx context.Context, image shell.PreparedImage) error {
	var reserved int64
	free, err := d.acquireForPlacement(ctx, image.RootID, &reserved)
	if err != nil {
		return err
	}
	defer free()
	return d.placeUnderWriter(ctx, image)
}

func (d *Directory) placeUnderWriter(ctx context.Context, image shell.PreparedImage) error {
	d.mu.Lock()
	err := d.open(ctx)
	d.mu.Unlock()
	if err != nil {
		return ErrUnavailable
	}
	unpin, err := d.pin(ctx, false)
	if err != nil {
		return err
	}
	defer unpin()
	mode := "rw"
	if image.Prior < 0 {
		mode = "rwc"
	} else if _, err := os.Lstat(d.committedPath(image.RootID)); errors.Is(err, os.ErrNotExist) {
		return shell.ErrReplaced
	}
	live, err := d.seize(ctx, image.RootID, mode)
	if err != nil {
		return err
	}
	defer live.close(ctx)
	return d.place(ctx, live, image)
}

type heldPlacer struct {
	d   *Directory
	key string
}

func (p heldPlacer) PlaceDecided(ctx context.Context, image shell.PreparedImage) error {
	if image.RootID != p.key {
		return ErrUnavailable
	}
	return p.d.placeUnderWriter(ctx, image)
}

func (p heldPlacer) DropImage(image shell.PreparedImage) error { return p.d.DropImage(image) }

func (d *Directory) finishDecidedUnderWriter(ctx context.Context, key string) error {
	if d.decisions == nil {
		return nil
	}
	return d.decisions.Finish(ctx, key, heldPlacer{d: d, key: key})
}

// DropImage removes an image that no decided change needs any more.
func (d *Directory) DropImage(image shell.PreparedImage) error { return d.dropImage(image.Image) }

func (d *Directory) committedPath(key string) string { return filepath.Join(d.dir, key+".sqlite") }

// place makes the live file equal to the prepared image, in one transaction.
// The image carries the commit receipt, so a repeated call sees that it is done.
func (d *Directory) place(ctx context.Context, live *liveFile, image shell.PreparedImage) error {
	ctx = context.WithoutCancel(ctx)
	generation, saved, err := live.standing(ctx, image.Operation)
	if err != nil {
		return err
	}
	if !saved {
		if generation != image.Prior {
			return shell.ErrReplaced
		}
		path := d.imagePath(image.Image)
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return shell.ErrReplaced
		}
		if err := live.restore(path); err != nil {
			return err
		}
	}
	info, err := os.Lstat(d.committedPath(image.RootID))
	if err != nil {
		return ErrUnavailable
	}
	if err := d.observeImage(image.RootID, info); err != nil {
		return err
	}
	ready, err := d.activation(ctx, image.RootID, "ro")
	if err != nil {
		return err
	}
	if !ready {
		if err := d.activated(ctx, image.RootID); err != nil {
			return err
		}
	}
	d.publishMu.Lock()
	defer d.publishMu.Unlock()
	if u := &d.usage; u.files != nil {
		u.total += info.Size() - u.files[image.RootID]
		u.files[image.RootID] = info.Size()
	}
	return nil
}

// liveFile is the only connection to a database while an image is placed.
type liveFile struct {
	db   *sql.DB
	conn *sql.Conn
}

// seize locks a database's file for one connection. The publication lock keeps
// a copy of the file, which holds a read lock, from being mistaken for a reader
// that stays.
func (d *Directory) seize(ctx context.Context, key, mode string) (_ *liveFile, err error) {
	d.publishMu.Lock()
	defer d.publishMu.Unlock()
	uri, err := ledgerURI(d.committedPath(key), mode)
	if err != nil {
		return nil, err
	}
	live := &liveFile{}
	defer func() {
		if err != nil {
			live.close(ctx)
			if locked(err) {
				err = ErrBusy
			}
		}
	}()
	if live.db, err = sql.Open("sqlite", uri); err != nil {
		return nil, err
	}
	if live.conn, err = live.db.Conn(ctx); err != nil {
		return nil, err
	}
	// Exclusive locking mode keeps the lock after the transaction that took it.
	err = sqlconn.Change(ctx, live.conn, "PRAGMA synchronous=FULL; PRAGMA main.locking_mode=EXCLUSIVE; BEGIN EXCLUSIVE; COMMIT")
	return live, err
}

// standing reads the generation of the live file, or -1 when it holds nothing
// yet, and whether operation is committed in it.
func (l *liveFile) standing(ctx context.Context, operation string) (generation int64, saved bool, err error) {
	var objects int
	if err := l.conn.QueryRowContext(ctx, "SELECT count(*) FROM main.sqlite_schema").Scan(&objects); err != nil || objects == 0 {
		return -1, false, err
	}
	err = l.conn.QueryRowContext(ctx, "SELECT generation, EXISTS(SELECT 1 FROM main.howl_commits WHERE operation=?) FROM main.howl_owner WHERE id=1", operation).Scan(&generation, &saved)
	return generation, saved, err
}

func (l *liveFile) restore(image string) error {
	uri, err := ledgerURI(image, "ro")
	if err != nil {
		return err
	}
	return l.conn.Raw(func(raw any) (err error) {
		target, ok := raw.(interface {
			NewRestore(string) (*sqlite.Backup, error)
		})
		if !ok {
			return errors.New("SQLite driver does not support online restore")
		}
		backup, err := target.NewRestore(uri)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, backup.Finish()) }()
		for more := true; more; {
			if more, err = backup.Step(256); err != nil {
				return err
			}
		}
		return nil
	})
}

// close removes the journal that exclusive locking keeps beside the file, which
// readers would take for an unfinished save, and gives the lock back.
func (l *liveFile) close(ctx context.Context) {
	if l == nil {
		return
	}
	if l.conn != nil {
		if _, err := l.conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA main.locking_mode=NORMAL; PRAGMA main.journal_mode=PERSIST; PRAGMA main.journal_mode=DELETE"); err != nil {
			slog.WarnContext(ctx, "a session database keeps a finished journal until its next writer", "error", err)
		}
		_ = l.conn.Close()
	}
	if l.db != nil {
		_ = l.db.Close()
	}
}
