package sourceapi

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRetiredProjectCleansUpWatchLifecycleMaps(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	waitWatchJobDrained(t, server.Watch, p.ID)
	testutil.FailErr(t, "stop watch before retirement", server.Watch.StopProjectWatch(t.Context(), p.ID))

	server.Watch.watchBindingMu.Lock()
	st, hasState := server.Watch.watchStates[p.ID]
	parkedBefore := hasState && st.parked
	epochBefore := uint64(0)
	if hasState {
		epochBefore = st.epoch
	}
	server.Watch.watchBindingMu.Unlock()
	if !parkedBefore || epochBefore == 0 {
		t.Fatalf("expected parked project lifecycle state before delete, got parked=%t epoch=%d", parkedBefore, epochBefore)
	}

	resume, err := server.Watch.SuspendProjectWatch(t.Context(), p.ID)
	testutil.FailErr(t, "suspend before delete", err)
	testutil.FailErr(t, "delete project", server.Watch.ProjectRegistry.Delete(t.Context(), p.ID))
	resume()
	testutil.FailErr(t, "stop retired project watch", server.Watch.StopProjectWatch(t.Context(), p.ID))
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)

	server.Watch.watchBindingMu.Lock()
	_, hasStateAfter := server.Watch.watchStates[p.ID]
	server.Watch.watchBindingMu.Unlock()
	if hasStateAfter {
		t.Fatalf("expected retired project lifecycle state cleaned up, got state=%t", hasStateAfter)
	}
}
