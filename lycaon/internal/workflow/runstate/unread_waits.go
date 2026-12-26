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

// RunRef names a run where its record cannot be read.
type RunRef struct{ ID, SessionID, ProjectID string }

// UnreadWaits says which runs wait because their data cannot be read. The waits
// live in this process, so nothing about them is stored.
type UnreadWaits struct {
	// Publish shows a run with its present state; an error leaves that to do.
	Publish func(ctx context.Context, run RunRef) error
	// PublishUnread says of a run that cannot be shown that its record is not
	// readable. It is told once, until the run can be shown again.
	PublishUnread func(ctx context.Context, run RunRef)

	mu   sync.Mutex
	runs map[string]*unreadRun
	// publishing keeps the state shown last the newest one.
	publishing sync.Mutex
}

type unreadRun struct {
	ref   RunRef
	held  int
	waits map[UnreadFact]int
	shown UnreadFact
	// unreadTold is set while clients know that the record is not readable.
	unreadTold bool
}

func (r *unreadRun) fact() UnreadFact {
	for _, fact := range []UnreadFact{UnreadRun, UnreadWorkers} {
		if r.waits[fact] > 0 {
			return fact
		}
	}
	return ""
}

// Follow keeps the name of a run until release is called, so that its waits can
// be shown while its record cannot be read.
func (w *UnreadWaits) Follow(ref RunRef) (release func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	run := w.entry(ref.ID)
	run.ref = ref
	run.held++
	return sync.OnceFunc(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		// Nobody shows the run's waits any more, so a failed show is not owed.
		if run.held--; run.held == 0 && run.fact() == "" {
			delete(w.runs, ref.ID)
		}
	})
}

func (w *UnreadWaits) entry(runID string) *unreadRun {
	run := w.runs[runID]
	if run == nil {
		run = &unreadRun{ref: RunRef{ID: runID}, waits: map[UnreadFact]int{}}
		if w.runs == nil {
			w.runs = map[string]*unreadRun{}
		}
		w.runs[runID] = run
	}
	return run
}

// unshown reports that clients do not know the present state of the run.
func (r *unreadRun) unshown() bool { return r.unreadTold || r.fact() != r.shown }

// Begin records that a run waits for a fact until end is called.
func (w *UnreadWaits) Begin(runID string, fact UnreadFact) (end func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	run := w.entry(runID)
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
	w.mu.Lock()
	defer w.mu.Unlock()
	if run := w.runs[runID]; run != nil {
		return run.fact()
	}
	return ""
}

// Show publishes a run whose state differs from the one shown last.
func (w *UnreadWaits) Show(ctx context.Context, runID string) {
	if !w.unshown(runID) {
		return
	}
	w.publishing.Lock()
	defer w.publishing.Unlock()
	w.mu.Lock()
	run := w.runs[runID]
	if run == nil || !run.unshown() {
		w.mu.Unlock()
		return
	}
	ref, fact := run.ref, run.fact()
	run.held++
	w.mu.Unlock()

	err := w.Publish(ctx, ref)

	w.mu.Lock()
	tell := err != nil && !run.unreadTold
	run.unreadTold = err != nil
	if err == nil {
		run.shown = fact
	}
	run.held--
	w.forgetSettled(runID, run)
	w.mu.Unlock()
	if tell {
		w.PublishUnread(ctx, ref)
	}
}

func (w *UnreadWaits) unshown(runID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	run := w.runs[runID]
	return run != nil && run.unshown()
}

// forgetSettled drops a run that nothing holds and that is shown as it is.
func (w *UnreadWaits) forgetSettled(runID string, run *unreadRun) {
	if run.held == 0 && run.fact() == "" && !run.unshown() {
		delete(w.runs, runID)
	}
}
