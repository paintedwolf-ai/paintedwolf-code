package bgprocess

import (
	"sync"
	"time"
)

// BeginPersonWait marks a job as waiting on a person, such as an approval
// card, until the returned func runs. Overlapping waits count once.
func (r *Registry) BeginPersonWait(sessionID, handle string) func() {
	if r == nil {
		return func() {}
	}
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return func() {}
	}
	r.jobs.mu.Lock()
	proc.personWaits++
	if proc.personWaits == 1 {
		proc.personWaitSince = time.Now().UTC()
	}
	r.jobs.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.jobs.mu.Lock()
			defer r.jobs.mu.Unlock()
			proc.personWaits--
			if proc.personWaits == 0 {
				proc.personWaited += time.Now().UTC().Sub(proc.personWaitSince)
			}
		})
	}
}

// RunTime is how long a job has run, less the time it waited on a person, as its
// end will report it.
func (r *Registry) RunTime(sessionID, handle string) time.Duration {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return 0
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	now := time.Now().UTC()
	if proc.hasExit {
		now = proc.finishedAt
	}
	return Completion{StartedAt: proc.startedAt, FinishedAt: now, PersonWait: proc.personWaitedLocked(now)}.RunTime()
}

// personWaitedLocked is the job's time waiting on a person up to at.
func (p *Process) personWaitedLocked(at time.Time) time.Duration {
	if p.completedPersonWait != nil {
		return *p.completedPersonWait
	}
	waited := p.personWaited
	if p.personWaits > 0 && at.After(p.personWaitSince) {
		waited += at.Sub(p.personWaitSince)
	}
	return waited
}
