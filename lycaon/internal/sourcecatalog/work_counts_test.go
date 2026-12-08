package sourcecatalog

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A first index pass covers the whole tree; a named change is one more pass
// that covers only that change. Each started pass completes.
func TestIndexWalksCountPassesPerRoot(t *testing.T) {
	c, root := indexFixture(t)
	root.ID = "work-count-root"
	writeIndexFile(t, root.Path, "src/a.go", "package src\n")
	waitIndex(t, c, root)
	walks := func() (started, full, completed int64) {
		return catalogWalksStarted.Count(root.ID), catalogWalksFull.Count(root.ID), catalogWalksCompleted.Count(root.ID)
	}
	if started, full, completed := walks(); started != 1 || full != 1 || completed != 1 {
		t.Fatalf("first pass counted started %d, full %d, completed %d; want 1 each", started, full, completed)
	}

	writeIndexFile(t, root.Path, "src/b.go", "package src\n")
	c.InvalidateRoot(root.Path, "src")
	waitIndex(t, c, root)
	if started, full, completed := walks(); started != 2 || full != 1 || completed != 2 {
		t.Fatalf("incremental pass counted started %d, full %d, completed %d; want 2, 1, 2", started, full, completed)
	}
}

// Only an admission that found another writer holding the gate counts as waited.
func TestWriteAdmissionCountsWaitedAdmissions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate writeAdmission
		acquired, waited := writeAdmissions.Count("acquired"), writeAdmissions.Count("waited")
		release, err := gate.Lock(t.Context())
		testutil.FailErr(t, "first admission", err)
		if writeAdmissions.Count("acquired")-acquired != 1 || writeAdmissions.Count("waited") != waited {
			t.Fatal("an uncontended admission was not counted as acquired without waiting")
		}
		admitted := make(chan func(), 1)
		go func() {
			next, err := gate.Lock(context.Background())
			testutil.FailErr(t, "second admission", err)
			admitted <- next
		}()
		synctest.Wait()
		release()
		(<-admitted)()
		if got := writeAdmissions.Count("acquired") - acquired; got != 2 {
			t.Fatalf("two admissions counted %d acquired", got)
		}
		if got := writeAdmissions.Count("waited") - waited; got != 1 {
			t.Fatalf("one contended admission counted %d waited", got)
		}
	})
}
