// Package snapshottest builds source publications on a test's own database.
package snapshottest

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Open keeps the shared watcher lifetime through the store's final cleanup.
// The observation directory can fail independently of the source content store.
func Open(t testing.TB, database db.Handle, observationDir string) *sourcesnapshot.Store {
	t.Helper()
	repochangetest.Acquire(t)
	store := sourcesnapshot.New(
		database,
		sourceblob.New(t.TempDir()),
		filepath.Join(observationDir, "observations.db"),
		backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
			backgroundwork.ResourceMetadata: {Total: 1},
			backgroundwork.ResourceIO:       {Total: 1},
			backgroundwork.ResourceCPU:      {Total: 1},
		}),
	)
	t.Cleanup(func() { testutil.FailErr(t, "close snapshot store", store.Close()) })
	return store
}
