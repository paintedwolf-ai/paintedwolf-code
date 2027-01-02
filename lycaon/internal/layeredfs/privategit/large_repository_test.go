package privategit

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// What the store writes down, it reads back in the next process, however much a repository holds.
func TestLeaseOfAnyNumberOfObjectsOutlivesItsProcess(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "store")
	store, err := NewRetainedObjectStoreContext(t.Context(), root)
	testutil.FailErr(t, "open store", err)
	oids := make([]string, 400_000)
	for i := range oids {
		oids[i] = fmt.Sprintf("%040x", i)
	}
	id, err := store.RetainForView("view", oids)
	testutil.FailErr(t, "retain", err)

	reopened, err := NewRetainedObjectStoreContext(t.Context(), root)
	testutil.FailErr(t, "reopen store", err)
	lease := reopened.leases[id]
	if lease == nil || len(lease.oids) != len(oids) {
		t.Fatalf("lease after reopening: %v", lease != nil)
	}
}

func TestRepositoryWithManyRefsOpensAgainInTheNextProcess(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	trunk := filepath.Join(base, "trunk")
	testutil.FailErr(t, "project", os.Mkdir(trunk, 0o755))
	testutil.FailErr(t, "file", os.WriteFile(filepath.Join(trunk, "file"), []byte("content\n"), 0o644))
	gittest.InitCommit(t, trunk, "base")
	head := strings.TrimSpace(gittest.Run(t, trunk, "rev-parse", "HEAD"))
	var refs strings.Builder
	for i := range 5_000 {
		fmt.Fprintf(&refs, "%s refs/remotes/origin/topic-%05d\n", head, i)
	}
	testutil.FailErr(t, "refs", os.WriteFile(filepath.Join(trunk, ".git", "packed-refs"), []byte(refs.String()), 0o644))

	for process := range 2 {
		mgr := newTestManager(t, base)
		core := newMountedViewWithManager(t, mgr, "many-refs", trunk)
		_, err := mgr.InitRepo(t.Context(), "many-refs", ".")
		testutil.FailErr(t, fmt.Sprintf("open in process %d", process), err)
		// The next process finds the view as this one left it, so the lease stays.
		waitForKeepers(t, mgr, "many-refs")
		mgr.views = map[string]*managedView{}
		testutil.FailErr(t, "close the view", core.ReleaseView())
	}
}
