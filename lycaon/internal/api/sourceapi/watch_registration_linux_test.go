//go:build linux

package sourceapi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSubfolderChangeIsReportedAfterAFailedFolderList(t *testing.T) {
	repochangetest.Acquire(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	nested := filepath.Join(root, "a", "b")
	testutil.FailErr(t, "mkdir nested", os.MkdirAll(nested, 0o755))
	var lists atomic.Int32
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.CatalogSnapshot = func(context.Context, string, []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			lists.Add(1)
			return sourcecatalog.Snapshot{}, errors.New("list failed")
		}
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)
	t.Cleanup(func() {
		testutil.FailErr(t, "stop watch", server.Watch.StopProjectWatch(context.Background(), p.ID))
	})
	server.Watch.EnsureSourceWatch(t.Context(), p.ID)
	if lists.Load() == 0 {
		t.Fatal("the folder list was not requested")
	}
	testutil.WaitFor(t, "every folder is registered", func() bool { return repochange.Coverage(root).Complete })
	before := repochange.CurrentEpoch(root)
	testutil.FailErr(t, "write in the subfolder", os.WriteFile(filepath.Join(nested, "later.txt"), []byte("x"), 0o600))
	testutil.WaitFor(t, "the subfolder change is reported", func() bool { return !repochange.EpochCurrent(root, before) })
}
