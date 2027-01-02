// Package catalogtest prepares source inventories for tests.
package catalogtest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

// ControlRoot gives one test sole control of root in the process catalog. Call
// it before writing files: macOS can report them after the inventory settles.
// The inventory and watch end with the test, as they do when a root is
// detached. The catalog keeps a bounded number of inventories, so one that
// outlives its test can displace those of later tests.
func ControlRoot(t testing.TB, root string) {
	t.Helper()
	repochangetest.ControlStream(t, root, repochange.SettleQuiet)
	t.Cleanup(func() {
		for _, path := range []string{root, fspath.CanonicalPath(root)} {
			testutil.FailErr(t, "release test root", sourcecatalog.Process().Trees.ReleaseTreeRoot(context.WithoutCancel(t.Context()), path))
			repochange.CloseRoot(path)
		}
	})
}

// AwaitIndex waits for discovery to settle, including large fixtures under race instrumentation.
func AwaitIndex(ctx context.Context, catalog *sourcecatalog.Catalog, projectID string, root sourcecatalog.Root) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		status, err := catalog.Trees.IndexStatus(ctx, projectID, root)
		if err != nil {
			return err
		}
		if status.Complete && !status.Refreshing && status.Error == "" {
			return nil
		}
		if status.State == sourcecatalog.StateFailed {
			return fmt.Errorf("prepare source inventory: %s", status.Error)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}
