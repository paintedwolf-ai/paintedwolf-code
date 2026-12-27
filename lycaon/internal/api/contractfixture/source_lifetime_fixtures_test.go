package contractfixture

import (
	"runtime"
	"testing"
	"weak"

	hostapi "github.com/lycaon/lycaon/internal/api"
)

func TestStopBackgroundOnCleanupReleasesOnceAndAllowsServerGC(t *testing.T) {
	var nilServer *hostapi.Server
	nilServer.ReleaseSourcesOnce(func() {
		t.Fatal("nil server should not invoke release callback")
	})

	var ref weak.Pointer[hostapi.Server]
	var calls int

	t.Run("subtest", func(t *testing.T) {
		srv := NewTestServer(t)
		srv.ReleaseSourcesOnce(nil)
		// Registered before the outer StopBackgroundOnCleanup so LIFO teardown
		// runs StopBackgroundOnCleanup first, then verifies a later hook is skipped.
		t.Cleanup(func() {
			srv.ReleaseSourcesOnce(func() {
				calls++
			})
		})
		StopBackgroundOnCleanup(t, srv)
		ref = weak.Make(srv)
	})

	if calls != 0 {
		t.Fatalf("second teardown invoked release callback %d times after first cleanup", calls)
	}

	// Verify repeated ReleaseSourcesOnce on a fresh server invokes fn only once.
	var fresh hostapi.Server
	var freshCalls int
	fresh.ReleaseSourcesOnce(func() { freshCalls++ })
	fresh.ReleaseSourcesOnce(func() { freshCalls++ })
	if freshCalls != 1 {
		t.Fatalf("fresh server ReleaseSourcesOnce ran %d times, want 1", freshCalls)
	}

	for range 20 {
		runtime.GC()
		if ref.Value() == nil {
			return
		}
	}
	t.Fatal("test server remained reachable after StopBackgroundOnCleanup completed")
}
