//go:build linux || darwin

package sourcesnapshot

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every way to capture a tree that did not change leaves the database as it was,
// whatever the watcher vouches for and however many surveys it takes. It compares
// the whole database, so a table added later is covered. It does not see the
// rebuildable index of observations, which has its own file.
func TestACaptureOfAnUnchangedTreeWritesNothing(t *testing.T) {
	for _, status := range []repochange.SettleStatus{repochange.SettleQuiet, repochange.SettleUnproven, repochange.SettleUnsettled, repochange.SettleUnwatched} {
		for _, promises := range []bool{true, false} {
			t.Run(fmt.Sprintf("status %v, file system promises %v", status, promises), func(t *testing.T) {
				store := openSnapshotStore(t)
				if !promises {
					promiseNothing(store)
				}
				controlWatcher(store, func(string) repochange.SettleStatus { return status })
				root, _ := surveyedTree(t)
				repochangetest.Settle(t, root)

				var file string
				testutil.FailErr(t, "find the database", store.db.QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file))
				pool, err := sql.Open("sqlite", "file:"+filepath.ToSlash(file)+"?mode=ro")
				testutil.FailErr(t, "open the database again", err)
				t.Cleanup(func() { _ = pool.Close() })
				other, err := pool.Conn(t.Context())
				testutil.FailErr(t, "connect", err)
				t.Cleanup(func() { _ = other.Close() })
				version := func() (v int64) {
					testutil.FailErr(t, "read data version", other.QueryRowContext(t.Context(), `PRAGMA data_version`).Scan(&v))
					return v
				}
				for _, unwatched := range []bool{false, true} {
					for _, verify := range []Verify{VerifyStat, VerifyContent, VerifyContentOnLag, VerifyReread} {
						req := Request{Roots: []Root{{Path: root}}, Verify: verify, Unwatched: unwatched}
						first, err := store.Ensure(t.Context(), req)
						testutil.FailErr(t, "capture", err)
						before := version()
						again, err := store.Ensure(t.Context(), req)
						testutil.FailErr(t, "capture again", err)
						if again.ID != first.ID {
							t.Fatalf("%s unwatched=%v: an unchanged tree has two snapshots", verify, unwatched)
						}
						if version() != before {
							t.Errorf("%s unwatched=%v: a capture of an unchanged tree wrote to the store", verify, unwatched)
						}
					}
				}
			})
		}
	}
}
