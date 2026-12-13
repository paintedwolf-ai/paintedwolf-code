package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLedgerPagesInterleavedRootsAndBothSidesOfRename(t *testing.T) {
	ctx := t.Context()
	store, _, database, owner := openTestWatchStore(t)
	ledger := sourceledger.New(database, t.TempDir(), sourceledger.Timing{})
	person := testdbseed.OwnerID(t, database)
	roots := []WatchRootGrant{{Label: "first", Path: t.TempDir()}, {Label: "second", Path: t.TempDir()}}
	for i := range roots {
		roots[i].RootID = testdbseed.InsertProjectRootWithID(t, database, owner.ProjectID, "root-"+roots[i].Label, roots[i].Path)
	}
	input := func(i int, path string) sourceledger.RecordInput {
		return sourceledger.RecordInput{ProjectID: owner.ProjectID, RecordLocation: sourceledger.RecordLocation{RootID: roots[i].RootID, Path: path},
			Origin: api.SourceChangeOriginUser, PersonID: person, Cause: "user_save", CaptureQuality: "exact", Op: api.SourceChangeOpCreate, After: []byte("a")}
	}
	start := input(0, "tracked")
	testutil.FailErr(t, "seed ledger", ledger.Record(ctx, start))
	file := func(i int) string { return filepath.Join(roots[i].Path, "tracked") }
	testutil.FailErr(t, "seed file", os.WriteFile(file(0), start.After, 0o600))
	auth := Authority{ProjectDir: roots[0].Path, Roots: roots}
	register := func(labels ...string) RegisterReceipt {
		t.Helper()
		req := RegisterRequest{Owner: owner, Authority: auth, Repeat: true}
		for _, label := range labels {
			req.Conditions = append(req.Conditions, awaitstore.Condition{Kind: "file_change", Root: label, Path: "tracked"})
		}
		r, err := store.Register(ctx, req)
		testutil.FailErr(t, "register ledger selectors", err)
		return r
	}
	both := register("first", "second")
	old := register("first")
	dest := register("second")
	var batch []sourceledger.RecordInput
	for i := range ledgerPageSize {
		row := input(i%2, fmt.Sprintf("other-%03d", i))
		row.OperationID = "unrelated"
		batch = append(batch, row)
	}
	testutil.FailErr(t, "record interleaved page", ledger.RecordBatch(ctx, batch))
	change := start
	change.Op = api.SourceChangeOpWrite
	change.Before, change.After = []byte("a"), []byte("b")
	testutil.FailErr(t, "record change beyond page", ledger.Record(ctx, change))
	change.Before, change.After = change.After, change.Before
	testutil.FailErr(t, "revert beyond page", ledger.Record(ctx, change))
	check := func(receipt RegisterReceipt, want int) {
		t.Helper()
		view, err := store.Inspect(ctx, owner, receipt.Handle)
		testutil.FailErr(t, "inspect ledger matches", err)
		if view.PendingMatches != want {
			t.Fatalf("watch %s expected %d effects, got %+v", receipt.Handle, want, view)
		}
	}
	testutil.FailErr(t, "reconcile reverted file", store.NotifyWorkspaceChange(ctx, owner.ProjectID, roots[0].Path))
	check(both, 2)
	check(old, 2)
	check(dest, 0)
	move := input(1, "tracked")
	move.Op = api.SourceChangeOpRename
	move.FromRootID, move.FromPath = roots[0].RootID, "tracked"
	move.Before = []byte("a")
	testutil.FailErr(t, "record cross-root move", ledger.Record(ctx, move))
	testutil.FailErr(t, "move file", os.Rename(file(0), file(1)))
	for _, root := range roots {
		testutil.FailErr(t, "reconcile both projections", store.NotifyWorkspaceChange(ctx, owner.ProjectID, root.Path))
	}
	check(old, 3)
	check(dest, 1)
	check(both, 3)
}
