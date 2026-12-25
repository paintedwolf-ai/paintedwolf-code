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
	for i := range 2*MaxReconcileFiles + ledgerPageSize {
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

func TestUnrelatedLedgerPageCannotMaskDigestChangeDuringRestart(t *testing.T) {
	ctx := t.Context()
	store, clock, database, owner := openTestWatchStore(t)
	dir := t.TempDir()
	root := testdbseed.InsertProjectRootWithID(t, database, owner.ProjectID, "digest", dir)
	for i := range 65 {
		testutil.FailErr(t, "populate large manifest", os.WriteFile(filepath.Join(dir, fmt.Sprintf("%02d.ts", i)), []byte("a"), 0o600))
	}
	receipt, err := store.Register(ctx, RegisterRequest{Owner: owner, Repeat: true,
		Authority:  Authority{ProjectDir: dir, Roots: []WatchRootGrant{{RootID: root, Label: "repo", Path: dir}}},
		Conditions: []awaitstore.Condition{{Kind: "file_change", Root: "repo", Path: ".", Glob: "*.ts"}},
	})
	testutil.FailErr(t, "register digest selector", err)
	testutil.FailErr(t, "change external file", os.WriteFile(filepath.Join(dir, "00.ts"), []byte("b"), 0o600))
	ledger := sourceledger.New(database, t.TempDir(), sourceledger.Timing{})
	testutil.FailErr(t, "publish unrelated ledger entry", ledger.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: root, Path: "different.txt"}, ProjectID: owner.ProjectID,
		Origin: api.SourceChangeOriginExternal, Op: api.SourceChangeOpCreate, After: []byte("outside selector"),
	}))
	for range 2 {
		store = NewStore(database, clock, ProjectRootAuthority(database))
		testutil.FailErr(t, "recover digest selector", store.Recover(ctx))
		view, err := store.Inspect(ctx, owner, receipt.Handle)
		testutil.FailErr(t, "inspect digest resync", err)
		if view.PendingMatches != 1 || view.LatestMatch == nil || view.LatestMatch.Outcome != "resync" {
			t.Fatalf("expected exactly one resync: %+v", view)
		}
	}
}

func TestColdManifestDistinguishesOwnEffectFromUnrecordedChange(t *testing.T) {
	ctx := t.Context()
	store, clock, database, owner := openTestWatchStore(t)
	dir := t.TempDir()
	root := testdbseed.InsertProjectRootWithID(t, database, owner.ProjectID, "large", dir)
	write := func(name, body string) {
		t.Helper()
		testutil.FailErr(t, "write selector", os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	for i := range 65 {
		write(fmt.Sprintf("%02d", i), "a")
	}
	ledger := sourceledger.New(database, t.TempDir(), sourceledger.Timing{})
	effect := sourceledger.RecordInput{RecordLocation: sourceledger.RecordLocation{RootID: root, Path: "00"}, ProjectID: owner.ProjectID, Origin: api.SourceChangeOriginAgent, SessionID: owner.SessionID, Cause: "agent_edit", Op: api.SourceChangeOpCreate, After: []byte("a")}
	testutil.FailErr(t, "seed own file", ledger.Record(ctx, effect))
	receipt, err := store.Register(ctx, RegisterRequest{Owner: owner, Repeat: true,
		Authority:  Authority{ProjectDir: dir, Roots: []WatchRootGrant{{RootID: root, Label: "repo", Path: dir}}},
		Conditions: []awaitstore.Condition{{Kind: "file_change", Root: "repo", Path: "."}},
	})
	testutil.FailErr(t, "watch directory", err)
	for i, body := range []string{"b", "c"} {
		effect.Op = api.SourceChangeOpWrite
		effect.Before, effect.After = effect.After, []byte(body)
		testutil.FailErr(t, "own change", ledger.Record(ctx, effect))
		write(effect.Path, body)
		if i == 1 {
			write("01", "external")
		}
		store = NewStore(database, clock, ProjectRootAuthority(database))
		testutil.FailErr(t, "recover directory", store.Recover(ctx))
		view, err := store.Inspect(ctx, owner, receipt.Handle)
		testutil.FailErr(t, "inspect directory", err)
		if view.PendingMatches != i || (i == 1 && (view.LatestMatch == nil || view.LatestMatch.Outcome != "resync")) {
			t.Fatalf("own change %s: %+v", body, view)
		}
	}
}
