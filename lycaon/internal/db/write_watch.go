package db

import (
	"sync"
	"sync/atomic"
)

// writeWatch wakes maintenance waiting for a quiet writer when foreground
// write activity begins; writes pay nothing while nobody waits.
type writeWatch struct {
	watchers atomic.Int32
	mu       sync.Mutex
	began    chan struct{}
}

func (w *writeWatch) watch()   { w.watchers.Add(1) }
func (w *writeWatch) unwatch() { w.watchers.Add(-1) }

// next closes on the first write activity after it is called.
func (w *writeWatch) next() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.began == nil {
		w.began = make(chan struct{})
	}
	return w.began
}

func (w *writeWatch) notify() {
	if w.watchers.Load() == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.began != nil {
		close(w.began)
		w.began = nil
	}
}
