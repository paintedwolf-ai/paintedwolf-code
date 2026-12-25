//go:build linux

package sessions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestCredentialNonrecursiveSharedWatchCapExhaustion verifies the shared 4,096
// watch registration budget across two attached roots on nonrecursive Linux
// hosts: explicit incomplete status, zero false proof, and full validation at
// expiry. Recursive watch platforms have no such budget.
func TestCredentialNonrecursiveSharedWatchCapExhaustion(t *testing.T) {
	repochangetest.Acquire(t)
	t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))

	files := credentialFilesFixture(t)
	root1 := gitrepo.CanonicalDir(t.TempDir())
	root2 := gitrepo.CanonicalDir(t.TempDir())
	for i := range 2200 {
		testutil.FailErr(t, "mkdir root1 dir", os.MkdirAll(filepath.Join(root1, fmt.Sprintf("d%04d", i)), 0o700))
	}
	for i := range 2200 {
		testutil.FailErr(t, "mkdir root2 dir", os.MkdirAll(filepath.Join(root2, fmt.Sprintf("d%04d", i)), 0o700))
	}
	testutil.FailErr(t, "attach root1", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r1", ProjectID: "proj-1", Path: root1, Label: "root1", IsPrimary: 1, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
	}))
	testutil.FailErr(t, "attach root2", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r2", ProjectID: "proj-1", Path: root2, Label: "root2", IsPrimary: 0, AddedAt: "2026-01-01T00:00:01Z", Kind: "attached",
	}))

	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	files.index.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	testutil.FailErr(t, "initial cold await across two roots", awaitCredentials(t.Context(), files))

	cov1 := repochange.CredentialCoverage(root1)
	cov2 := repochange.CredentialCoverage(root2)
	if cov1.Complete && cov2.Complete {
		t.Fatalf("expected shared 4,096 watch budget exhaustion across 4,400 dirs; got cov1=%+v cov2=%+v", cov1, cov2)
	}
	incompleteRoot, incompleteID := root2, "r2"
	if !cov1.Complete {
		incompleteRoot, incompleteID = root1, "r1"
	}
	cov := repochange.CredentialCoverage(incompleteRoot)
	if cov.Complete || !cov.StableIncomplete {
		t.Fatalf("exhausted root coverage = %+v, want Complete=false StableIncomplete=true", cov)
	}

	beforePasses := rootPasses(t, files, "proj-1", incompleteID)
	repochange.NotifyCoverageResync(t.Context(), incompleteRoot)
	testutil.FailErr(t, "await after resync on incomplete root", awaitCredentials(t.Context(), files))
	afterResyncPasses := rootPasses(t, files, "proj-1", incompleteID)
	if afterResyncPasses <= beforePasses {
		t.Fatalf("incomplete root suppressed resync (false proof): before=%d after=%d", beforePasses, afterResyncPasses)
	}

	nowMu.Lock()
	now = now.Add(repochange.CoverageRevalidationInterval - time.Second)
	nowMu.Unlock()
	testutil.FailErr(t, "warm await before revalidation expiry", awaitCredentials(t.Context(), files))
	if got := rootPasses(t, files, "proj-1", incompleteID); got != afterResyncPasses {
		t.Fatalf("revalidated before expiry: got=%d want=%d", got, afterResyncPasses)
	}

	nowMu.Lock()
	now = now.Add(2 * time.Second)
	nowMu.Unlock()
	testutil.FailErr(t, "full revalidation at expiry", awaitCredentials(t.Context(), files))
	if got := rootPasses(t, files, "proj-1", incompleteID); got <= afterResyncPasses {
		t.Fatalf("did not run full validation at expiry: before=%d after=%d", afterResyncPasses, got)
	}
}
