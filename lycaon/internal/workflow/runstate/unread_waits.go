package runstate

import (
	"context"
	"sync"
)

// UnreadFact names the data a waiting run could not read.
type UnreadFact string

const (
	UnreadRun     UnreadFact = "run"
	UnreadWorkers UnreadFact = "workers"
)

// UnreadWaits says which runs wait because their data cannot be read. The waits
// live in this process, so nothing about them is stored.
type UnreadWaits struct {
	// Publish shows a run with its present state; an error leaves that to do.
	Publish func(ctx context.Context, runID string) error

	mu   sync.Mutex
	runs map[string]*unreadRun
	// publishing keeps the state shown last the newest one.
	publishing sync.Mutex
}

type unreadRun struct {
	waits map[UnreadFact]int
	shown UnreadFact
}

func (r *unreadRun) fact() UnreadFact {
	for _, fact := range []UnreadFact{UnreadRun, UnreadWorkers} {
		if r.waits[fact] > 0 {
			return fact
		}
	}
	return ""
}

// Begin records that a run waits for a fact until end is called.
func (w *UnreadWaits) Begin(runID string, fact UnreadFact) (end func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	run := w.runs[runID]
	if run == nil {
		run = &unreadRun{waits: map[UnreadFact]int{}}
		if w.runs == nil {
			w.runs = map[string]*unreadRun{}
		}
		w.runs[runID] = run
	}
	run.waits[fact]++
	return sync.OnceFunc(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		run.waits[fact]--
		w.forgetSettled(runID, run)
	})
}

// Of returns what a run waits for, or nothing.
func (w *UnreadWaits) Of(runID string) UnreadFact {
	if w == nil {
		return ""
	}
	fact, _ := w.state(runID)
	return fact
}

// Show publishes a run whose state differs from the one shown last.
func (w *UnreadWaits) Show(ctx context.Context, runID string) {
	if fact, shown := w.state(runID); fact == shown {
		return
	}
	w.publishing.Lock()
	defer w.publishing.Unlock()
	fact, shown := w.state(runID)
	if fact == shown || w.Publish(ctx, runID) != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	run := w.runs[runID]
	run.shown = fact
	w.forgetSettled(runID, run)
}

func (w *UnreadWaits) state(runID string) (fact, shown UnreadFact) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if run := w.runs[runID]; run != nil {
		return run.fact(), run.shown
	}
	return "", ""
}

// forgetSettled drops a run that waits for nothing and is shown so.
func (w *UnreadWaits) forgetSettled(runID string, run *unreadRun) {
	if run.fact() == "" && run.shown == "" {
		delete(w.runs, runID)
	}
}
