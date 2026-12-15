package navcapture

import (
	"context"
	"github.com/lycaon/lycaon/internal/filekind"
	"time"
)

// PreparedCalls returns only a previously admitted graph. Source serializes
// release with readers and refuses a stale generation or a busy selection.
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
	if v == nil || v.session != m.BindingSession || v.rootPath != cleanAbs(m.RootPath) || v.source.ValidateCalls(ctx, v.id) != nil {
		return nil
	}
	return &PreparedCalls{view: v}
}

// Keep at most one quarter of the existing capture budget across all
// retained Sources. Only the prepared graph escapes the background flight.
func (idx *CaptureIndex) keepPrepared(build *snapshotBuild, v *bindingView) {
	idx.mu.Lock()
	build.mu.Lock()
	ok := !build.closed && !build.invalidated && idx.builds[build.key] == build && len(build.subscribers) > 0
	build.mu.Unlock()
	if !ok || v.charged > idx.maxBytes/4 || v.session == "" || idx.scopeInvalidationGens[v.scopeID] != v.gen {
		idx.mu.Unlock()
		return
	}
	if idx.prepared == nil {
		idx.prepared = map[string]*bindingView{}
	}
	var retired []*bindingView
	retire := func(key string) {
		old := idx.prepared[key]
		delete(idx.prepared, key)
		old.timer.Stop()
		retired = append(retired, old)
	}
	if idx.prepared[build.key] != nil {
		retire(build.key)
	}
	for {
		total := v.charged
		var key string
		for k, old := range idx.prepared {
			total += old.charged
			if key == "" || old.used.Before(idx.prepared[key].used) {
				key = k
			}
		}
		if total <= idx.maxBytes/4 && len(idx.prepared) < 8 {
			break
		}
		retire(key)
	}
	idx.prepared[build.key] = v
	v.cached = true
	idx.activeBytes -= v.charged
	idx.bytes += v.charged
	v.used = time.Now()
	v.timer = time.AfterFunc(time.Minute, func() { idx.evictBindings(func(other *bindingView) bool { return other == v }) })
	idx.mu.Unlock()
	for _, old := range retired {
		old.dispose()
	}
}

func (idx *CaptureIndex) evictBindings(match func(*bindingView) bool) {
	idx.mu.Lock()
	var evicted []*bindingView
	for k, v := range idx.prepared {
		if match(v) {
			delete(idx.prepared, k)
			v.timer.Stop()
			evicted = append(evicted, v)
		}
	}
	idx.mu.Unlock()
	for _, v := range evicted {
		v.dispose()
	}
}

// ClearBindings fences pending registrations before retiring session views.
func (idx *CaptureIndex) ClearBindings(session string) {
	if idx == nil || session == "" {
		return
	}
	idx.mu.Lock()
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
	idx.evictBindings(func(v *bindingView) bool { return v.session == session })
}
