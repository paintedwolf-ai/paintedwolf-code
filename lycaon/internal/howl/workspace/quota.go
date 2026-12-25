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

// Charge free pages and retired roots. The private directory has a sole
// owner. Audit it once on opening a writer, then reconcile actual file sizes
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
		return ErrUnavailable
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
			return ErrUnavailable
		}
		for _, e := range entries {
			name := e.Name()
			if name == ledgerName || !strings.HasSuffix(name, ".sqlite") {
				continue
			}
			info, err := os.Lstat(filepath.Join(d.dir, name))
			if err != nil || !info.Mode().IsRegular() {
				return ErrUnavailable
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

// admitWriter checks that key has no writer and that an inventory exists. The
// caller holds publishMu and then marks the writer.
func (d *Directory) admitWriter(ctx context.Context, key string) error {
	u := &d.usage
	if u.writers == nil {
		u.writers = map[string]bool{}
	}
	if u.writers[key] {
		return ErrBusy
	}
	if u.files != nil {
		return nil
	}
	if len(u.writers) != 0 {
		return ErrBusy
	}
	return d.audit(ctx)
}

// acquireReader takes the writer lease of a root that will not grow. It takes
// the file as it is now, so a file that left or came back since the inventory
// changes only its own entry and no other root's writer is disturbed. Opening
// the file can finish an interrupted transaction, so it claims the file too.
func (d *Directory) acquireReader(ctx context.Context, key string) (_ func(), err error) {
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
	if err := d.admitWriter(ctx, key); err != nil {
		return nil, err
	}
	u := &d.usage
	u.writers[key] = true
	return sync.OnceFunc(func() {
		d.publishMu.Lock()
		defer d.publishMu.Unlock()
		defer free()
		delete(u.writers, key)
		if u.files == nil {
			return
		}
		var size int64
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			size = info.Size()
		}
		u.total += size - u.files[key]
		u.files[key] = size
	}), nil
}

// Root growth and its rollback journal have a separate transient ceiling.
// A database created here uses 4 KiB pages. Allow one original page per
// journal record, an aligned header block per page and record overhead.
func (d *Directory) acquire(ctx context.Context, key string) (_ func(), err error) {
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
	if err := d.admitWriter(ctx, key); err != nil {
		return nil, err
	}
	u := &d.usage
	before := u.files[key]
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) || err == nil && (!info.Mode().IsRegular() || info.Size() != before) || err != nil && before != 0 {
		u.files = nil
		return nil, ErrStale
	}
	charge := int64(shell.RootBytes) + (before/shell.PageBytes+1)*(shell.PageBytes+8)
	if charge > SessionBytes-u.reserved {
		return nil, shell.ErrQuota
	}
	u.writers[key] = true
	u.reserved += charge
	return sync.OnceFunc(func() {
		d.publishMu.Lock()
		defer d.publishMu.Unlock()
		defer free()
		delete(u.writers, key)
		u.reserved -= charge
		info, err := os.Lstat(path)
		if err == nil && info.Mode().IsRegular() && info.Size() == u.files[key] || errors.Is(err, os.ErrNotExist) && u.files[key] == 0 {
			return
		}
		// An interrupted or uncertain commit forces a fresh physical inventory
		// after all active owners settle. Do not infer success from a file length.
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
		return ErrUnavailable
	}
	if n <= 0 || n > shell.RootBytes || n > SessionBytes-u.total+u.files[key] {
		return shell.ErrQuota
	}
	if err := privateSidecars(filepath.Join(d.dir, key+".sqlite"), false); err != nil {
		return err
	}
	if err := commit(); err != nil {
		return err
	}
	u.total += n - u.files[key]
	u.files[key] = n
	return nil
}
