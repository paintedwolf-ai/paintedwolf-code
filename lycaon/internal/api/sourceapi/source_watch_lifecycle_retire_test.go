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
	_, hasStopped := server.Watch.watchStopped[p.ID]
	_, hasEpoch := server.Watch.watchLifecycleEpoch[p.ID]
	server.Watch.watchBindingMu.Unlock()
	if !hasStopped || !hasEpoch {
		t.Fatalf("expected stopped project lifecycle entries before delete, got stopped=%t epoch=%t", hasStopped, hasEpoch)
	}

	resume, err := server.Watch.SuspendProjectWatch(t.Context(), p.ID)
	testutil.FailErr(t, "suspend before delete", err)
	testutil.FailErr(t, "delete project", server.Watch.ProjectRegistry.Delete(t.Context(), p.ID))
	resume()
	testutil.FailErr(t, "stop retired project watch", server.Watch.StopProjectWatch(t.Context(), p.ID))
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)

	server.Watch.watchBindingMu.Lock()
	_, hasStoppedAfter := server.Watch.watchStopped[p.ID]
	_, hasEpochAfter := server.Watch.watchLifecycleEpoch[p.ID]
	server.Watch.watchBindingMu.Unlock()
	if hasStoppedAfter || hasEpochAfter {
		t.Fatalf("expected retired project lifecycle maps cleaned up, got stopped=%t epoch=%t", hasStoppedAfter, hasEpochAfter)
	}
}
