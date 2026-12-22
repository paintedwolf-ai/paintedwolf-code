package repoinfo

import "time"

// providerClock paces measurements; tests advance it instead of waiting.
// A nil clock reads the wall clock.
type providerClock interface {
	Now() time.Time
	AfterFunc(time.Duration, func()) (stop func() bool)
}

func (p *fileProvider) now() time.Time {
	if p.clock == nil {
		return time.Now()
	}
	return p.clock.Now()
}

func (p *fileProvider) afterFunc(d time.Duration, f func()) func() bool {
	if p.clock == nil {
		return time.AfterFunc(d, f).Stop
	}
	return p.clock.AfterFunc(d, f)
}

// measurementPace spaces measurements of one root by their own cost.
func measurementPace(b *Brief) time.Duration {
	return max(briefRevalidateAfter, 10*b.measurementDuration)
}

func (b *Brief) certifiedRecently(now time.Time) bool {
	if b.certifiedAt.IsZero() {
		return false
	}
	age := now.Sub(b.certifiedAt)
	return age >= 0 && age < measurementPace(b)
}

func (p *fileProvider) idleLocked() bool { return len(p.warming)+len(p.following) == 0 }

// beginWorkLocked opens a busy interval for Wait and advances Epoch.
func (p *fileProvider) beginWorkLocked() {
	if p.idleLocked() {
		p.idle = make(chan struct{})
	}
	p.epoch++
}

func (p *fileProvider) endWork(forget func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	forget()
	if p.idleLocked() {
		close(p.idle)
	}
}

// scheduleFollowUp gives an unsettled brief that no analysis will revisit
// work that ends in a settled notification: an admitting status check, and
// a measurement once pacing allows when the index has moved on.
func (p *fileProvider) scheduleFollowUp(projectDir string, cached *Brief) bool {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return false
	}
	if _, ok := p.following[projectDir]; ok {
		p.mu.Unlock()
		return true
	}
	if p.following == nil {
		p.following = make(map[string]struct{})
	}
	p.beginWorkLocked()
	p.following[projectDir] = struct{}{}
	p.mu.Unlock()
	go func() {
		defer p.endWork(func() { delete(p.following, projectDir) })
		p.followUp(projectDir, cached)
	}()
	return true
}

func (p *fileProvider) followUp(projectDir string, cached *Brief) {
	files, err := p.indexGeneration(p.ctx, projectDir)
	if p.ctx.Err() != nil {
		return
	}
	switch {
	case err != nil || files.failed:
		p.certify(projectDir, cached, true)
		return
	case files.complete && !files.different(cached):
		p.certify(projectDir, cached, false)
		return
	case files.instance != cached.catalogInstance:
		// A replaced store's measurement cannot pace its replacement.
		if !p.scheduleAnalysis(projectDir, cached) {
			p.notifySettled(projectDir)
		}
		return
	}
	if !p.scheduleAnalysis(projectDir, nil) {
		p.deferFollowUp(projectDir, p.load(projectDir))
	}
}

type deferredFollowUp struct{ stop func() bool }

func (p *fileProvider) hasDeferred(projectDir string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.deferred[projectDir] != nil
}

// deferFollowUp schedules a measurement for when pacing allows. It is not
// background work: Wait and Busy ignore it, so readers keep the unsettled
// brief at once and quiescence never waits out the pace.
func (p *fileProvider) deferFollowUp(projectDir string, cached *Brief) {
	if cached == nil || !cached.Materialized || cached.restored {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.deferred[projectDir] != nil {
		return
	}
	if p.deferred == nil {
		p.deferred = make(map[string]*deferredFollowUp)
	}
	pending := &deferredFollowUp{}
	p.deferred[projectDir] = pending
	pending.stop = p.afterFunc(measurementPace(cached)-p.now().Sub(cached.GeneratedAt), func() {
		p.mu.Lock()
		current := p.deferred[projectDir] == pending
		if current {
			delete(p.deferred, projectDir)
		}
		p.mu.Unlock()
		if current && !p.scheduleAnalysis(projectDir, nil) {
			// A newer measurement or a closed provider already decided the brief.
			p.notifySettled(projectDir)
		}
	})
}

// certify records a completed status check against the measurement it
// checked. A newer measurement supersedes it and has already notified.
func (p *fileProvider) certify(projectDir string, checked *Brief, failed bool) {
	p.mu.Lock()
	if current := p.cache[projectDir]; current == checked {
		certified := cloneBrief(current)
		certified.certifiedAt, certified.certifyFailed = p.now(), failed
		if certified.Refreshing {
			certified.Refreshing, certified.Partial = false, failed || current.omissions
		}
		p.cache[projectDir] = certified
	}
	p.mu.Unlock()
	p.notifySettled(projectDir)
}

// forgetCertification drops a status check once a board peek can observe
// the index again, so a later check starts from the current status.
func (p *fileProvider) forgetCertification(projectDir string, cached *Brief) {
	if cached.certifiedAt.IsZero() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cache[projectDir] == cached {
		forgotten := cloneBrief(cached)
		forgotten.certifiedAt, forgotten.certifyFailed = time.Time{}, false
		p.cache[projectDir] = forgotten
	}
}
