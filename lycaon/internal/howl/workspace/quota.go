package workspace

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/shell"
)

// Charge free pages and retired roots. The private directory has a single
// holder. Audit it once on opening a writer, then reconcile actual file sizes
// at release. Scratch inventory counts all journals and the spelling ledger.
const SessionBytes int64 = 256 << 20

type diskUsage struct {
	files           map[string]int64
	writers         map[string]bool
	attempted       map[string]bool
	total, reserved int64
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
			if info.Size() > shell.RootBytes {
				return shell.Quota(hardening.BoundDatabase, shell.RootBytes)
			}
			if info.Size() > SessionBytes-total {
				return shell.Quota(hardening.BoundSession, SessionBytes)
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
	return d.reserveWriter(ctx, key, false, func(before int64) (int64, error) {
		charge := int64(shell.RootBytes) + journalBytes(before)
		if charge > SessionBytes-d.usage.reserved {
			return 0, noWriterSlot(charge)
		}
		return charge, nil
	})
}

func journalBytes(size int64) int64 { return (size/shell.PageBytes + 1) * (shell.PageBytes + 8) }

// acquireHeld takes one writer of a program that saves several databases
// together, and charges the image and the journal that placing it needs. held
// is what the program already reserved. Its databases fit the session limit, so
// only other work can be in the way.
func (d *Directory) acquireHeld(ctx context.Context, key string, held *int64) (func(), error) {
	return d.reserveWriter(ctx, key, false, func(before int64) (int64, error) {
		charge := before + journalBytes(before)
		if d.usage.reserved > *held && charge > SessionBytes-d.usage.reserved {
			return 0, ErrBusy
		}
		*held += charge
		return charge, nil
	})
}

func (d *Directory) withPlacementWriter(ctx context.Context, key string, fn func() error) error {
	var held int64
	free, err := d.reserveWriter(ctx, key, false, func(before int64) (int64, error) {
		charge := before + journalBytes(before)
		if d.usage.reserved > held && charge > SessionBytes-d.usage.reserved {
			return 0, ErrBusy
		}
		held += charge
		return charge, nil
	})
	if err != nil {
		return err
	}
	// Opening a database places what was decided for it, also for a background
	// read, so this writer does not interrupt reads. One that is in the way
	// keeps the change waiting.
	defer d.telling(key, free)()
	return fn()
}

// claimRecovery holds the same exclusive file lease as a writer. It cannot grow
// the file, and must be able to report a missing root without disturbing
// another writer's publication.
func (d *Directory) claimRecovery(ctx context.Context, key string) (func(), error) {
	return d.reserveWriter(ctx, key, true, func(int64) (int64, error) { return 0, nil })
}

func (d *Directory) reserveWriter(ctx context.Context, key string, recovery bool, reserve func(before int64) (int64, error)) (_ func(), err error) {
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
		if charge, err = reserve(before); err != nil {
			return nil, err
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
	if n <= 0 || n > shell.RootBytes {
		return shell.Quota(hardening.BoundDatabase, shell.RootBytes)
	}
	if !u.fits(key, n) {
		return shell.Quota(hardening.BoundSession, SessionBytes)
	}
	if _, err := sidecars(filepath.Join(d.dir, key+".sqlite")); err != nil {
		return err
	}
	d.attempting(key)
	if err := commit(); err != nil {
		return err
	}
	u.total += n - u.files[key]
	u.files[key] = n
	return nil
}

// fits reports whether database key may grow to n bytes.
func (u *diskUsage) fits(key string, n int64) bool {
	return n > 0 && n <= shell.RootBytes && n <= SessionBytes-u.total-u.otherStaged(key)+u.files[key]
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
		return shell.Quota(hardening.BoundSession, SessionBytes)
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
	charge := int64(shell.RootBytes) + journalBytes(size)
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
	if n <= 0 || n > shell.RootBytes {
		return shell.Quota(hardening.BoundDatabase, shell.RootBytes)
	}
	if growth > SessionBytes-u.total-u.stagedTotal+u.staged[id] {
		return shell.Quota(hardening.BoundSession, SessionBytes)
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
	d.usage.chargeStaged(id, key, growth)
}

func (u *diskUsage) chargeStaged(id, key string, growth int64) {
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
	if size <= 0 || size > shell.RootBytes {
		return shell.Quota(hardening.BoundDatabase, shell.RootBytes)
	}
	if size > SessionBytes-u.total-u.stagedTotal-u.stagedCopyTotal {
		return shell.Quota(hardening.BoundSession, SessionBytes)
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
