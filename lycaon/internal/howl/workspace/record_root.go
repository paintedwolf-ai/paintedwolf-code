package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordcommits"
)

// HoldRoot takes the writer lease of an existing root file so that recovery can
// read its history. It never creates a file.
func (d *Directory) HoldRoot(ctx context.Context, key string) (recordcommits.HeldRoot, error) {
	d.mu.Lock()
	err := d.open(ctx)
	d.mu.Unlock()
	if err != nil {
		return nil, ErrUnavailable
	}
	unpin, err := d.pin(ctx, false)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(d.dir, key+".sqlite")
	release, err := d.acquire(ctx, key)
	if errors.Is(err, ErrStale) {
		// The file changed since the last inventory, which acquire has dropped.
		release, err = d.acquire(ctx, key)
	}
	if err != nil {
		unpin()
		if errors.Is(err, ErrBusy) {
			return nil, recordcommits.ErrRootBusy
		}
		return nil, err
	}
	held := &heldRoot{path: path, key: key, release: sync.OnceFunc(func() { release(); unpin() })}
	info, err := os.Lstat(path)
	if err == nil {
		err = d.observeImage(key, info)
	}
	if err == nil {
		err = privateSidecars(path, false)
	}
	if err != nil {
		held.Release()
		return nil, err
	}
	return held, nil
}

type heldRoot struct {
	path, key string
	release   func()
}

func (h *heldRoot) Verdict(ctx context.Context, operationID string, generation int64) (recordcommits.RootVerdict, error) {
	return shell.ReadRootVerdict(ctx, h.path, h.key, operationID, generation)
}

func (h *heldRoot) Release() { h.release() }
