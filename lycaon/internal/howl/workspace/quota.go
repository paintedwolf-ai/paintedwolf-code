package workspace

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/shell"
)

// Charge free pages and retired roots. The private directory has a single
// holder. Audit it once on opening a writer, then reconcile actual file sizes
// at release. Scratch inventory counts all journals and the spelling ledger.
const SessionBytes int64 = 256 << 20

type diskUsage struct {
	files           map[string]int64
	writers         map[string]bool
	total, reserved int64
}

func (d *Directory) audit(ctx context.Context) error {
	dir, err := os.Open(d.dir)
	if err != nil {
		return Unreadable(err)
	}
	defer func() { _ = dir.Close() }()
	files := map[string]int64{}
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := dir.ReadDir(64)
		if err != nil && !errors.Is(err, io.EOF) {
			return Unreadable(err)
		}
		for _, e := range entries {
			name := e.Name()
			if name == ledgerName || !strings.HasSuffix(name, ".sqlite") {
				continue
			}
			info, err := os.Lstat(filepath.Join(d.dir, name))
			if err != nil {
				return Unreadable(err)
			}
			if !info.Mode().IsRegular() {
				return unreadable("database is not a file")
			}
			if info.Size() > shell.RootBytes || info.Size() > SessionBytes-total {
				return shell.ErrQuota
			}
			files[strings.TrimSuffix(name, ".sqlite")] = info.Size()
			total += info.Size()
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	d.usage.files, d.usage.total = files, total
	return nil
}

// Root growth and its rollback journal have a separate transient ceiling.
// A database created here uses 4 KiB pages. Allow one original page per
// journal record, an aligned header block per page and record overhead.
func (d *Directory) acquire(ctx context.Context, key string) (func(), error) {
	return d.claim(ctx, key, false)
}

// Recovery holds the same exclusive file lease as a writer. It cannot grow
// the file, and must be able to report a missing root without disturbing
// another writer's publication.
func (d *Directory) claim(ctx context.Context, key string, recovery bool) (_ func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The claim can wait for a copy of this file. Other databases of the chat
	// keep publishing meanwhile.
	path := filepath.Join(d.dir, key+".sqlite")
	free, err := claimWrite(ctx, path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			free()
		}
	}()
	d.publishMu.Lock()
	defer d.publishMu.Unlock()
	u := &d.usage
	if u.writers[key] {
		return nil, ErrBusy
	}
	if u.files == nil {
		if len(u.writers) != 0 {
			return nil, ErrBusy
		}
		if err := d.audit(ctx); err != nil {
			return nil, err
		}
	}
	var charge int64
	if !recovery {
		before := u.files[key]
		info, err := os.Lstat(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			u.files = nil
			return nil, Unreadable(err)
		}
		if err == nil && (!info.Mode().IsRegular() || info.Size() != before) || err != nil && before != 0 {
			u.files = nil
			return nil, errReplaced
		}
		charge = int64(shell.RootBytes) + (before/shell.PageBytes+1)*(shell.PageBytes+8)
		if charge > SessionBytes-u.reserved {
			return nil, shell.ErrQuota
		}
	}
	if u.writers == nil {
		u.writers = map[string]bool{}
	}
	u.writers[key] = true
	u.reserved += charge
	return sync.OnceFunc(func() {
		d.publishMu.Lock()
		defer d.publishMu.Unlock()
		defer free()
		delete(u.writers, key)
		u.reserved -= charge
		if recovery {
			u.refresh(path, key)
			return
		}
		info, err := os.Lstat(path)
		if err == nil && info.Mode().IsRegular() && info.Size() == u.files[key] || errors.Is(err, os.ErrNotExist) && u.files[key] == 0 {
			return
		}
		// An interrupted or uncertain commit forces a fresh physical inventory
		// after all active writers settle. Do not infer success from a file length.
		u.files = nil
	}), nil
}

func (d *Directory) publish(ctx context.Context, key string, n int64, commit func() error) error {
	d.publishMu.Lock()
	defer d.publishMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	u := &d.usage
	if !u.writers[key] || u.files == nil || commit == nil {
		return unreadable("publication without a writer")
	}
	if n <= 0 || n > shell.RootBytes || n > SessionBytes-u.total+u.files[key] {
		return shell.ErrQuota
	}
	if _, err := sidecars(filepath.Join(d.dir, key+".sqlite")); err != nil {
		return err
	}
	if err := commit(); err != nil {
		return err
	}
	u.total += n - u.files[key]
	u.files[key] = n
	return nil
}

func (u *diskUsage) refresh(path, key string) {
	if u.files == nil {
		return
	}
	info, err := os.Lstat(path)
	var size int64
	switch {
	case err == nil && info.Mode().IsRegular():
		size = info.Size()
	case errors.Is(err, os.ErrNotExist):
	default:
		u.files = nil
		return
	}
	u.total += size - u.files[key]
	u.files[key] = size
}
