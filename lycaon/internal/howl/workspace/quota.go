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
	audits          int
	// staged holds each image's growth over its base, and stagedCopies the
	// base copy reserved before the image exists. stagedRoots names the root an
	// image publishes to, so its growth is not charged to that root twice.
	staged          map[string]int64
	stagedRoots     map[string]string
	stagedWriters   map[string]bool
	stagedTotal     int64
	stagedCopies    map[string]int64
	stagedCopyTotal int64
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
	d.usage.audits++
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
// changes only its own entry and no other root's writer is disturbed.
func (d *Directory) acquireReader(ctx context.Context, key string) (func(), error) {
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
		delete(u.writers, key)
		if u.files == nil {
			return
		}
		var size int64
		if info, err := os.Lstat(filepath.Join(d.dir, key+".sqlite")); err == nil && info.Mode().IsRegular() {
			size = info.Size()
		}
		u.total += size - u.files[key]
		u.files[key] = size
	}), nil
}

// Root growth and its rollback journal have a separate transient ceiling.
// A database created here uses 4 KiB pages. Allow one original page per
// journal record, an aligned header block per page and record overhead.
func (d *Directory) acquire(ctx context.Context, key string) (func(), error) {
	d.publishMu.Lock()
	defer d.publishMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.admitWriter(ctx, key); err != nil {
		return nil, err
	}
	u := &d.usage
	path := filepath.Join(d.dir, key+".sqlite")
	before := u.files[key]
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) || err == nil && (!info.Mode().IsRegular() || info.Size() != before) || err != nil && before != 0 {
		u.files = nil
		return nil, ErrStale
	}
	charge := int64(shell.RootBytes) + (before/shell.PageBytes+1)*(shell.PageBytes+8)
	if charge > SessionBytes-u.reserved {
		return nil, noWriterSlot(charge)
	}
	u.writers[key] = true
	u.reserved += charge
	return sync.OnceFunc(func() {
		d.publishMu.Lock()
		defer d.publishMu.Unlock()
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
	if n <= 0 || n > shell.RootBytes || n > SessionBytes-u.total-u.otherStaged(key)+u.files[key] {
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

// otherStaged is the staged growth that publishing key does not replace.
func (u *diskUsage) otherStaged(key string) int64 {
	total := u.stagedTotal
	for id, root := range u.stagedRoots {
		if root == key {
			total -= u.staged[id]
		}
	}
	return total
}

// noWriterSlot separates waiting for other writers to finish from a file that
// could never fit on its own.
func noWriterSlot(charge int64) error {
	if charge > SessionBytes {
		return shell.ErrQuota
	}
	return ErrBusy
}

// acquireStaged reserves a staged image's writer slot and rollback journal
// with the same charge a committed writer takes.
func (d *Directory) acquireStaged(ctx context.Context, id, path string) (func(), error) {
	d.publishMu.Lock()
	defer d.publishMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	u := &d.usage
	if u.stagedWriters[id] {
		return nil, ErrBusy
	}
	info, err := os.Lstat(path)
	var size int64
	switch {
	case err == nil && info.Mode().IsRegular():
		size = info.Size()
	case errors.Is(err, os.ErrNotExist):
	default:
		return nil, ErrStale
	}
	charge := int64(shell.RootBytes) + (size/shell.PageBytes+1)*(shell.PageBytes+8)
	if charge > SessionBytes-u.reserved {
		return nil, noWriterSlot(charge)
	}
	if u.stagedWriters == nil {
		u.stagedWriters = map[string]bool{}
	}
	u.stagedWriters[id] = true
	u.reserved += charge
	return sync.OnceFunc(func() {
		d.publishMu.Lock()
		defer d.publishMu.Unlock()
		delete(u.stagedWriters, id)
		u.reserved -= charge
	}), nil
}

// publishStaged charges the staged image's growth over its base against the
// session limit, alongside committed work, and commits only if it fits.
func (d *Directory) publishStaged(ctx context.Context, id, path string, base, n int64, commit func() error) error {
	d.publishMu.Lock()
	defer d.publishMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	u := &d.usage
	if !u.stagedWriters[id] || commit == nil {
		return ErrUnavailable
	}
	if u.files == nil {
		if len(u.writers) != 0 {
			return ErrBusy
		}
		if err := d.audit(ctx); err != nil {
			return err
		}
	}
	growth := max(n-base, 0)
	if n <= 0 || n > shell.RootBytes || growth > SessionBytes-u.total-u.stagedTotal+u.staged[id] {
		return shell.ErrQuota
	}
	if err := privateSidecars(path, false); err != nil {
		return err
	}
	if err := commit(); err != nil {
		return err
	}
	if u.staged == nil {
		u.staged = map[string]int64{}
	}
	u.stagedTotal += growth - u.staged[id]
	u.staged[id] = growth
	return nil
}

// chargeStaged sets a staged image's charge after its connection settled.
func (d *Directory) chargeStaged(id, key string, growth int64) {
	d.publishMu.Lock()
	defer d.publishMu.Unlock()
	u := &d.usage
	if u.staged == nil {
		u.staged = map[string]int64{}
	}
	if u.stagedRoots == nil {
		u.stagedRoots = map[string]string{}
	}
	u.stagedRoots[id] = key
	u.stagedTotal += growth - u.staged[id]
	u.staged[id] = growth
}

// reserveStagedCopyLocked reserves a staged image's logical copy size against
// remaining staged-byte capacity before cloning or copying. Caller holds
// d.publishMu.
func (d *Directory) reserveStagedCopyLocked(ctx context.Context, id string, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	u := &d.usage
	if u.files == nil {
		if len(u.writers) != 0 {
			return ErrBusy
		}
		if err := d.audit(ctx); err != nil {
			return err
		}
	}
	if size <= 0 || size > shell.RootBytes || size > SessionBytes-u.total-u.stagedTotal-u.stagedCopyTotal {
		return shell.ErrQuota
	}
	if u.stagedCopies == nil {
		u.stagedCopies = map[string]int64{}
	}
	u.stagedCopies[id] = size
	u.stagedCopyTotal += size
	return nil
}

func (d *Directory) releaseStaged(id string) {
	d.publishMu.Lock()
	defer d.publishMu.Unlock()
	u := &d.usage
	u.stagedTotal -= u.staged[id]
	delete(u.staged, id)
	delete(u.stagedRoots, id)
	u.stagedCopyTotal -= u.stagedCopies[id]
	delete(u.stagedCopies, id)
}
