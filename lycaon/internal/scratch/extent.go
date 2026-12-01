package scratch

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"sync"
)

// Extent is a revocable logical file in an anonymous arena. Reads retain its
// read lock until the OS operation finishes, including old snapshot readers.
type Extent struct {
	mu      sync.RWMutex
	store   *backingStore
	backing *backingFile
	domain  backingDomain
	pages   []int64
	size    int64
	limit   int64
	escrow  *CatalogReservation
	charged int64
}

func (e *Extent) Size() int64 { e.mu.RLock(); defer e.mu.RUnlock(); return e.size }

func (e *Extent) ReadAt(buf []byte, off int64) (int, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.backing == nil {
		return 0, os.ErrClosed
	}
	if off < 0 {
		return 0, os.ErrInvalid
	}
	n := 0
	for len(buf) > 0 && off < e.size {
		take := min(int64(len(buf)), backingPageBytes-off%backingPageBytes, e.size-off)
		start := e.pages[off/backingPageBytes]*backingPageBytes + off%backingPageBytes
		got, err := e.backing.file.ReadAt(buf[:take], start)
		n += got
		if err != nil {
			return n, err
		}
		off += take
		buf = buf[take:]
	}
	if len(buf) > 0 {
		return n, io.EOF
	}
	return n, nil
}
func (e *Extent) Write(buf []byte) (int, error) { return e.WriteContext(context.Background(), buf) }
func (e *Extent) WriteContext(ctx context.Context, buf []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.appendLocked(ctx, buf, e.size)
}
func (e *Extent) WriteAt(buf []byte, off int64) (int, error) {
	return e.WriteAtContext(context.Background(), buf, off)
}
func (e *Extent) WriteAtContext(ctx context.Context, buf []byte, off int64) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.appendLocked(ctx, buf, off)
}
func (e *Extent) appendLocked(ctx context.Context, buf []byte, off int64) (int, error) {
	if e.backing == nil {
		return 0, os.ErrClosed
	}
	if off != e.size || off < 0 || int64(len(buf)) > math.MaxInt64-off {
		return 0, os.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(buf) == 0 {
		return 0, nil
	}
	end := off + int64(len(buf))
	need := (end-1)/backingPageBytes + 1 - int64(len(e.pages))
	extra, charged, err := e.store.reserve(e.backing, need, e.limit, e.escrow)
	if err != nil {
		return 0, err
	}
	e.pages = append(e.pages, extra...)
	n := 0
	for len(buf) > 0 {
		take := min(int64(len(buf)), backingPageBytes-off%backingPageBytes)
		start := e.pages[off/backingPageBytes]*backingPageBytes + off%backingPageBytes
		written, err := e.backing.file.WriteAt(buf[:take], start)
		if err == nil {
			err = ctx.Err()
		}
		if err != nil || int64(written) != take {
			if err == nil {
				err = io.ErrShortWrite
			}
			e.pages = e.pages[:len(e.pages)-len(extra)]
			return 0, errors.Join(err, e.store.release(e.backing, extra, false, e.escrow, charged))
		}
		n += written
		off += take
		buf = buf[take:]
	}
	e.charged += charged
	e.size = end
	return n, nil
}
func (e *Extent) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.backing == nil {
		return nil
	}
	err := e.store.release(e.backing, e.pages, true, e.escrow, e.charged)
	e.backing = nil
	e.pages = nil
	e.size = 0
	return err
}
