package declindex

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/lycaon/lycaon/internal/workcount"
)

// Fill is the background read of a root. Only the store can stop it.
type Fill struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters atomic.Int64

	mu        sync.Mutex
	published []string
}

// Wait counts only files from the question that were committed before it
// stopped. An answer still has to verify the rows against the files again.
func (f *Fill) Wait(ctx context.Context, unread *filefacts.Unread) (int, error) {
	f.waiters.Add(1)
	defer f.waiters.Add(-1)
	select {
	case <-f.done:
	case <-ctx.Done():
	}
	if ctx.Err() == nil {
		return 0, nil
	}
	f.mu.Lock()
	published := f.published // The worker only appends.
	f.mu.Unlock()
	read := 0
	for _, name := range published {
		if unread.Has(name) {
			read++
		}
	}
	return read, ctx.Err()
}

// A question waiting on the root makes its next batch foreground work.
// The parser's memory bound still applies, and the worker yields between
// batches even while somebody waits.
func (s *Store) fillWorkers() int {
	if fill := s.currentFill(); fill != nil && fill.waiters.Load() > 0 {
		return min(boundedWorkers(false), tsparse.MaxAnalysisFiles)
	}
	return boundedWorkers(true)
}

func (s *Store) recordFill(paths []string) {
	if fill := s.currentFill(); fill != nil {
		fill.mu.Lock()
		fill.published = append(fill.published, paths...)
		fill.mu.Unlock()
	}
}

// Warm starts or coalesces a lazy background declaration scan for the given
// root. It returns the read and whether it started it.
func (m *Manager) Warm(
	ctx context.Context,
	tree Tree,
	extractor DeclarationExtractor,
	run func(runCtx context.Context),
) (*Fill, bool) {
	if m == nil || run == nil {
		return nil, false
	}
	if extractor == nil {
		extractor = m.DefaultExtractor()
	}
	if extractor == nil {
		return nil, false
	}
	store, err := m.StoreFor(ctx, tree)
	if err != nil {
		return nil, false
	}
	store.mu.Lock()
	if store.retire.retired || store.fill != nil {
		fill := store.fill
		store.mu.Unlock()
		return fill, false
	}
	warmCtx, cancel := context.WithCancel(workcount.Detached(context.WithoutCancel(ctx)))
	fill := &Fill{done: make(chan struct{}), cancel: cancel}
	store.fill = fill
	store.mu.Unlock()

	go func() {
		defer func() {
			store.mu.Lock()
			store.fill = nil
			cancel()
			close(fill.done)
			store.mu.Unlock()
		}()
		runCtx := warmCtx
		if m.host.AdmitBackground != nil {
			var release func()
			var admitErr error
			runCtx, release, admitErr = m.host.AdmitBackground(warmCtx, store.projectID, store.rootID, store.rootPath)
			if admitErr != nil {
				return
			}
			defer release()
		}
		run(runCtx)
	}()
	return fill, true
}
