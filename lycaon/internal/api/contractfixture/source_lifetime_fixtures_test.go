package contractfixture

import (
	"runtime"
	"testing"
	"weak"

	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStopBackgroundOnCleanupReleasesOnceAndAllowsServerGC(t *testing.T) {
	var ref weak.Pointer[hostapi.Server]

	t.Run("subtest", func(t *testing.T) {
		sqlDB := testdbfixture.Open(t, "projects.db")
		// NewTestServer registers the outer StopBackgroundOnCleanup before sqlDB
		// is closed below; the inner StopBackgroundOnCleanup runs first in LIFO
		// order while sqlDB is open, then sqlDB closes, then the outer teardown
		// must succeed without reading the closed registry again.
		srv := NewTestServer(t, func(d *hostapi.Dependencies) {
			d.Core.Projects = project.NewSQLRegistry(sqlDB)
		})
		t.Cleanup(func() {
			testutil.FailErr(t, "close project registry db", sqlDB.Close())
		})
		StopBackgroundOnCleanup(t, srv)
		ref = weak.Make(srv)
	})

	for range 20 {
		runtime.GC()
		if ref.Value() == nil {
			return
		}
	}
	t.Fatal("test server remained reachable after StopBackgroundOnCleanup completed")
}
