package command

import (
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/personwait"
)

// programWaits routes one program's waits on a person to the run time it may
// hold its call before it is exposed as a background job and, once the program runs in the background, to its job.
type programWaits struct {
	mu        sync.Mutex
	clock     commandprogram.Clock
	budget    *personwait.Budget
	job       func() (end func())
	open      int
	endJob    func()
	heldSince time.Time
	held      time.Duration
}

func (w *programWaits) BeginHumanWait() func() {
	endBudget := w.budget.BeginHumanWait()
	w.mu.Lock()
	w.open++
	if w.open == 1 {
		w.heldSince = w.clock.Now()
		if w.job != nil {
			w.endJob = w.job()
		}
	}
	w.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			endBudget()
			w.mu.Lock()
			defer w.mu.Unlock()
			w.open--
			if w.open == 0 {
				w.held += w.clock.Now().Sub(w.heldSince)
				if w.endJob != nil {
					w.endJob()
					w.endJob = nil
				}
			}
		})
	}
}

func (w *programWaits) personWait(at time.Time) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.open > 0 {
		return w.held + max(0, at.Sub(w.heldSince))
	}
	return w.held
}

// promoted reports later waits, and any open now, to the program's job.
func (w *programWaits) promoted(job func() (end func())) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.job = job
	if w.open > 0 {
		w.endJob = job()
	}
}
