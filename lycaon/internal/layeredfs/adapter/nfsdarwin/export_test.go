//go:build darwin

package nfsdarwin

import (
	"context"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/nfsserver"
)

// MountFactsForView returns the recorded MountFacts for the primary root of viewID.
func (a *Adapter) MountFactsForView(viewID string) (MountFacts, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if st, ok := a.views[viewID]; ok {
		if m := st.mounts[st.primaryRoot]; m != nil {
			return m.facts, true
		}
	}
	return MountFacts{}, false
}

// ServerForView returns the primary *nfsserver.Server for viewID, or nil if unknown.
func (a *Adapter) ServerForView(viewID string) *nfsserver.Server {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if st, ok := a.views[viewID]; ok {
		if m := st.mounts[st.primaryRoot]; m != nil {
			return m.server
		}
	}
	return nil
}

// LastFlushStatsForView returns the counts of regular files and directories synced during the most
// recent flush on viewID.
func (a *Adapter) LastFlushStatsForView(viewID string) (filesSynced, dirsSynced int) {
	a.mu.RLock()
	st := a.views[viewID]
	a.mu.RUnlock()
	if st == nil {
		return 0, 0
	}
	return int(st.lastFilesSynced.Load()), int(st.lastDirsSynced.Load())
}

// SetBarrierHooks configures the QuiesceHook and FlushClientHook for viewID.
func (a *Adapter) SetBarrierHooks(
	viewID string,
	quiesceHook func(ctx context.Context, viewID string) error,
	flushClientHook func(ctx context.Context, viewID string) error,
) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.views[viewID]
	if !ok || st == nil {
		return &adapter.AdapterError{AdapterID: adapter.AdapterNFSDarwin, Op: "set_barrier_hooks", ReasonCode: adapter.ReasonViewNotFound, Diagnostic: viewID}
	}
	st.quiesceHook = quiesceHook
	st.flushHook = flushClientHook
	return nil
}

// KillServerForView forcibly closes the loopback NFSv3 server for viewID to simulate a mid-session server crash.
func (a *Adapter) KillServerForView(viewID string) error {
	a.mu.RLock()
	st, ok := a.views[viewID]
	a.mu.RUnlock()
	if !ok || st == nil {
		return &adapter.AdapterError{AdapterID: adapter.AdapterNFSDarwin, Op: "kill_server", ReasonCode: adapter.ReasonViewNotFound, Diagnostic: viewID}
	}
	for rootID, m := range st.mounts {
		m.serverDead.Store(true)
		if m.server != nil {
			_ = m.server.Close()
		}
		if st.privateGitMgr != nil {
			st.privateGitMgr.RevokeMountedViewBinding(viewID, rootID)
		}
	}
	return nil
}
