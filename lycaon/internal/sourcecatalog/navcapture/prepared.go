package navcapture

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse"
)

// The detached projection shares the existing cache budget. Never retain a
// build, manifest, request context, source reader or authority callback.
type callBudget struct {
	index *CaptureIndex
	root  string
}

func (b callBudget) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	idx := b.index
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if root != b.root || n < 0 || n > idx.maxBytes/4-idx.preparedBytes || n > idx.maxBytes-idx.activeBytes-idx.bytes {
		return nil, graph.ErrLimit
	}
	idx.preparedBytes += n
	idx.bytes += n
	idx.peakBytes = max(idx.peakBytes, idx.bytes+idx.activeBytes)
	return func() {
		idx.mu.Lock()
		defer idx.mu.Unlock()
		idx.preparedBytes -= n
		idx.bytes -= n
	}, nil
}

type callSnapshot struct {
	mixed                               bool
	id                                  graph.Identity
	calls                               *graph.PreparedCalls
	scopeID, session, rootPath, version string
	gen                                 uint64
	timer                               *time.Timer
	used                                time.Time
}

// PreparedCalls is a short-lived selection under the current occurrence's
// authority. The index never stores this wrapper.
type PreparedCalls struct {
	snapshot *callSnapshot
	validate func(context.Context, graph.Identity) error
}

func (idx *CaptureIndex) PreparedCalls(ctx context.Context, req ReachRequest) *PreparedCalls {
	m := req.Manifest
	if !req.BindCalls || m.BindingCurrent == nil || !m.Enumerated || !m.BindingCurrent() || m.Authorize == nil || ctx.Err() != nil {
		return nil
	}
	key := snapshotBuildKey(m, filekind.LanguageFamily(req.Language))
	idx.mu.Lock()
	v := idx.prepared[key]
	if v != nil {
		v.used = time.Now()
	}
	idx.mu.Unlock()
	if v == nil || v.session != m.BindingSession || v.rootPath != cleanAbs(m.RootPath) {
		return nil
	}
	current, authorize := m.BindingCurrent, m.Authorize
	return &PreparedCalls{snapshot: v, validate: func(check context.Context, scope graph.Identity) error {
		if check.Err() != nil {
			return check.Err()
		}
		if scope != v.id || v.version != sourceparse.New().Version() || !current() || idx.ScopeInvalidationGen(v.scopeID) != v.gen || !authorize(check) {
			return graph.ErrRevoked
		}
		return nil
	}}
}

func (p *PreparedCalls) LookupCalls(ctx context.Context, target graph.CallTarget, limit int) graph.CallResult {
	if p == nil {
		return graph.CallResult{Reason: "unprepared"}
	}
	v := p.snapshot
	r, err := v.calls.LookupCalls(ctx, v.id, target, limit, p.validate)
	if err != nil || r.Scope != v.id {
		return graph.CallResult{Reason: "unavailable"}
	}
	// The graph saw the complete eligible family. Excluded languages
	// limit global coverage without making same-family imports ambiguous.
	if v.mixed && r.Complete {
		r.Complete, r.Reason = false, "partial_analysis"
	}
	return r
}
func (p *PreparedCalls) ValidateCalls(ctx context.Context) bool {
	return p == nil || p.snapshot.calls.ValidateCalls(ctx, p.snapshot.id, p.validate) == nil
}

// Evict the previous version for this lane and keep at most eight snapshots
// under the byte cap. Expiry is absolute even under sustained warm reads.
func (idx *CaptureIndex) keepPrepared(build *snapshotBuild, v *callSnapshot) bool {
	idx.mu.Lock()
	build.mu.Lock()
	ok := !build.closed && !build.invalidated && idx.builds[build.key] == build && len(build.subscribers) > 0
	build.mu.Unlock()
	if !ok || v.session == "" || idx.scopeInvalidationGens[v.scopeID] != v.gen {
		idx.mu.Unlock()
		return false
	}
	if idx.prepared == nil {
		idx.prepared = map[string]*callSnapshot{}
	}
	var retired []*callSnapshot
	retire := func(key string) {
		old := idx.prepared[key]
		delete(idx.prepared, key)
		old.timer.Stop()
		retired = append(retired, old)
	}
	var oldest string
	for k, old := range idx.prepared {
		if k == build.key || old.id.Visibility == v.id.Visibility && old.id.RootID == v.id.RootID && old.id.SnapshotID != v.id.SnapshotID {
			retire(k)
			continue
		}
		if oldest == "" || old.used.Before(idx.prepared[oldest].used) {
			oldest = k
		}
	}
	if len(idx.prepared) >= 8 {
		retire(oldest)
	}
	delete(idx.attempts, build.key)
	idx.prepared[build.key] = v
	v.used = time.Now()
	v.timer = time.AfterFunc(time.Minute, func() { idx.evictBindings(func(other *callSnapshot) bool { return other == v }) })
	idx.mu.Unlock()
	for _, old := range retired {
		_ = old.calls.Close()
	}
	return true
}
func (idx *CaptureIndex) evictBindings(match func(*callSnapshot) bool) {
	idx.mu.Lock()
	var evicted []*callSnapshot
	for k, v := range idx.prepared {
		if match(v) {
			delete(idx.prepared, k)
			v.timer.Stop()
			evicted = append(evicted, v)
		}
	}
	idx.mu.Unlock()
	for _, v := range evicted {
		_ = v.calls.Close()
	}
}

// ClearBindings fences pending registrations before retiring session views.
func (idx *CaptureIndex) ClearBindings(session string) {
	if idx == nil || session == "" {
		return
	}
	idx.mu.Lock()
	for key, attempt := range idx.attempts {
		if attempt.session == session {
			delete(idx.attempts, key)
		}
	}
	for _, elem := range idx.entries {
		ent := elem.Value.(*captureCacheEntry)
		if ent.rich != nil && ent.rich.session == session {
			idx.bytes -= ent.rich.bytes
			ent.bytes -= ent.rich.bytes
			ent.rich = nil
		}
	}
	var builds []*snapshotBuild
	for k, b := range idx.builds {
		if b.manifest.BindingSession == session {
			delete(idx.builds, k)
			builds = append(builds, b)
		}
	}
	idx.mu.Unlock()
	for _, b := range builds {
		b.invalidate()
	}
	idx.evictBindings(func(v *callSnapshot) bool { return v.session == session })
}

// ReplayPrepared covers the interval between initial publication and
// settlement. An overlapping build may have finished and detached by then.
// Replay only fully cached selections, under normal CPU admission.
func (idx *CaptureIndex) ReplayPrepared(ctx context.Context, req ReachRequest) (ReachResult, *PreparedCalls) {
	p := idx.PreparedCalls(ctx, req)
	if p == nil {
		return ReachResult{}, nil
	}
	release, err := idx.broker.Acquire(ctx, backgroundwork.Request{
		Key: "nav-replay:" + snapshotBuildKey(req.Manifest, filekind.LanguageFamily(req.Language)), Lane: req.Manifest.ScopeID,
		Priority: backgroundwork.PriorityProactive, Resources: []backgroundwork.Resource{backgroundwork.ResourceCPU},
	})
	if err != nil {
		return ReachResult{}, nil
	}
	defer release()
	if !p.ValidateCalls(ctx) {
		return ReachResult{}, nil
	}
	req.cacheOnly, req.AllowPrefilter = true, false
	result := idx.LookupReach(ctx, req)
	if !result.Coverage.Complete || !p.ValidateCalls(ctx) {
		return ReachResult{}, nil
	}
	return result, p
}
