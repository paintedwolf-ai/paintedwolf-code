package workspace_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

func reviewFixture(t *testing.T) (*registry, string, *workspace.Directory, *workspace.Frame, string) {
	t.Helper()
	ctx := t.Context()
	r := roots(root("src", "src"))
	dir := t.TempDir()
	d := workspace.NewDirectory(dir, nil)
	f, err := d.Capture(ctx, r, r.Scope)
	testutil.FailErr(t, "capture", err)
	key := f.Entries()[0].Key
	path := t.TempDir()
	b, err := f.StoredBroker(path, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return fakeSource{}, closer(func() error { return nil }), nil
	})
	testutil.FailErr(t, "review", err)
	lease, err := b.Open(ctx, filepath.Join(path, "src.db"), false)
	testutil.FailErr(t, "open", err)
	if err := lease.Close(); err != nil {
		testutil.FailErr(t, "close", err)
	}
	return r, dir, d, f, key
}
func submitIntent(t *testing.T, ctx context.Context, reviews *workspace.Reviews, in relation.Intent) workspace.Review {
	t.Helper()
	if err := reviews.Enqueue(ctx, in); err != nil {
		testutil.FailErr(t, "enqueue", err)
	}
	list, err := reviews.List(ctx)
	if err != nil || len(list) == 0 || list[0].State != "ready" || list[0].Digest == "" || list[0].Intent.PlanID != in.PlanID || list[0].Intent.Origin != in.Origin {
		t.Fatalf("proposal %+v err %v", list, err)
	}
	return list[0]
}

// TestPlansNameEveryTarget covers a plan with several targets. Each has its own
// row under the receipt that asked, and a later request that shares any of them
// replaces the whole earlier plan.
func TestPlansNameEveryTarget(t *testing.T) {
	ctx := t.Context()
	_, _, _, f, key := reviewFixture(t)
	reviews, err := f.Reviews(key, reviewBudget{}, func(context.Context, relation.Intent) (relation.Preview, []string, error) {
		return relation.Preview{Digest: "proof", Hunks: []relation.Hunk{{Path: "a.go", End: 1, Original: "X", Replacement: "Y", Digest: "source"}}}, []string{"v1"}, nil
	})
	testutil.FailErr(t, "reviews", err)
	ask := func(receipt string, sites ...string) string {
		in := relation.Intent{RootID: key, OperationID: receipt, SnapshotID: "now", PreviewOnly: true}
		for _, site := range sites {
			in.Retarget = append(in.Retarget, relation.Retarget{SiteID: site, ExpectedCalleeID: "old", ReplacementID: "new"})
		}
		in.PlanID, _, err = in.Outbox()
		testutil.FailErr(t, "encode", err)
		testutil.FailErr(t, "enqueue", reviews.Enqueue(ctx, in))
		return in.PlanID
	}
	first, second, third := ask("one", "a", "b"), ask("two", "c"), ask("three", "b", "d")
	c, err := reviews.Catalog(ctx, key)
	testutil.FailErr(t, "catalog", err)
	got := map[string]string{}
	for _, row := range c["edit_plans"] {
		got[fmt.Sprintf("%s/%s", row[1], row[2])] = fmt.Sprintf("%s %s", row[0], row[5])
	}
	want := map[string]string{
		"one/a": first + " canceled", "one/b": first + " canceled", "two/c": second + " ready",
		"three/b": third + " ready", "three/d": third + " ready",
	}
	if !maps.Equal(got, want) {
		t.Fatalf("plans %v, want %v", got, want)
	}
}

func TestReviewedIntentDisposition(t *testing.T) {
	ctx := t.Context()
	r, dir, d, f, key := reviewFixture(t)
	base := "v1"
	var failure error
	calls := 0
	proposal := func(ctx context.Context, in relation.Intent) (relation.Preview, []string, error) {
		calls++
		return relation.Preview{Digest: "proof", Hunks: []relation.Hunk{{Path: "a.go", Start: 0, End: 1, Original: "X", Replacement: in.Rename[0].NewName, Digest: "source"}}}, []string{base}, failure
	}
	reviews, err := f.Reviews(key, reviewBudget{}, proposal)
	testutil.FailErr(t, "reviews", err)
	newIntent := func(name string) relation.Intent {
		in := relation.Intent{Origin: relation.Origin{SessionID: "session", Agent: "worker", Turn: 1, MessageID: "message", ToolCallID: "call"}, RootID: key, OperationID: "exec", SnapshotID: "exec", PreviewOnly: true, Rename: []relation.Rename{{DefinitionID: "x", NewName: name}}}
		id, _, err := in.Outbox()
		testutil.FailErr(t, "encode", err)
		in.PlanID = id
		return in
	}
	submit := func(name string) workspace.Review { return submitIntent(t, ctx, reviews, newIntent(name)) }
	first := submit("Y")
	for _, change := range []func(*relation.Origin){
		func(o *relation.Origin) { o.Agent = "parent" },
		func(o *relation.Origin) { o.SessionID = "other" },
		func(o *relation.Origin) { o.Turn++ },
		func(o *relation.Origin) { o.MessageID = "later" },
		func(o *relation.Origin) { o.ToolCallID = "other-call" },
	} {
		changed := first.Intent
		change(&changed.Origin)
		if err := reviews.Enqueue(ctx, changed); err == nil || calls != 1 {
			t.Fatal("accepted reattribution", changed.Origin, err)
		}
	}
	if err := reviews.Enqueue(ctx, first.Intent); err != nil || calls != 1 {
		t.Fatal("replayed intent", err, calls)
	}
	second := submit("Z")
	c, err := reviews.Catalog(ctx, key)
	if err != nil || len(c["edit_hunks"]) != 2 || c["edit_plans"][1][5] != "canceled" {
		t.Fatal("missing supersession", c, err)
	}
	publications := 0
	apply := func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, prepared func([]string) error) (int, bool, error) {
		if err := prepared([]string{"journal"}); err != nil {
			return 0, false, err
		}
		if !errors.Is(d.Close(), workspace.ErrBusy) {
			t.Fatal("cleared during review")
		}
		publications++
		return 1, false, nil
	}
	if _, err := reviews.Decide(ctx, first.Intent.PlanID, first.Digest, true, apply); !errors.Is(err, workspace.ErrStale) {
		t.Fatal("superseded", err)
	}
	if _, err := reviews.Decide(ctx, second.Intent.PlanID, first.Digest, true, apply); err == nil {
		t.Fatal("forged")
	}
	unread := errors.New("source unread")
	failure = unread
	if _, err := reviews.Decide(ctx, second.Intent.PlanID, second.Digest, true, apply); !errors.Is(err, unread) {
		t.Fatal("failed read settled the proposal", err)
	}
	failure = nil
	if list, err := reviews.List(ctx); err != nil || list[0].State != "ready" {
		t.Fatal("proposal lost after a failed read", list, err)
	}
	base = "v2"
	if _, err := reviews.Decide(ctx, second.Intent.PlanID, second.Digest, true, apply); !errors.Is(err, workspace.ErrStale) {
		t.Fatal("edited after review", err)
	}
	third := submit("W")
	ro, _ := f.Reviews(key, reviewBudget{}, nil)
	if _, err := ro.Decide(ctx, third.Intent.PlanID, third.Digest, true, apply); err == nil || publications != 0 {
		t.Fatal("read-only apply")
	}
	for i := 0; i < 2; i++ {
		result, err := reviews.Decide(ctx, third.Intent.PlanID, third.Digest, true, apply)
		if err != nil || result.State != "applied" || publications != 1 || len(result.JournalIDs) != 1 {
			t.Fatal(result, err, publications)
		}
		if err := d.Close(); err != nil {
			testutil.FailErr(t, "close", err)
		}
		d = workspace.NewDirectory(dir, nil)
		f, err = d.Capture(ctx, r, r.Scope)
		testutil.FailErr(t, "capture", err)
		reviews, err = f.Reviews(key, reviewBudget{}, proposal)
		testutil.FailErr(t, "reviews", err)
	}
	defer d.Close()
	fourth := submit("V")
	result, err := reviews.Decide(ctx, fourth.Intent.PlanID, fourth.Digest, true, func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, prepared func([]string) error) (int, bool, error) {
		if err := prepared([]string{"next"}); err != nil {
			testutil.FailErr(t, "prepared", err)
		}
		return 0, true, context.Canceled
	})
	if !errors.Is(err, context.Canceled) || result.State != "partial" {
		t.Fatal("lost uncertainty", result, err)
	}
	for _, prepared := range []bool{false, true} {
		item := submit(fmt.Sprintf("interruption-%t", prepared))
		observe := func(ctx context.Context, ref string) (bool, bool) {
			if ref != "durable" {
				t.Fatal(ref)
			}
			return true, true
		}
		contender, _ := f.Reviews(key, reviewBudget{}, proposal)
		func() {
			defer func() {
				if recover() != "interrupted" {
					t.Fatal("did not interrupt")
				}
			}()
			_, _ = reviews.Decide(ctx, item.Intent.PlanID, item.Digest, true, func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, record func([]string) error) (int, bool, error) {
				if _, err := contender.Reconcile(ctx, item.Intent.PlanID, item.Digest, observe); !errors.Is(err, workspace.ErrBusy) {
					t.Fatal("active decision reclaimed", err)
				}
				if _, err := contender.Decide(ctx, item.Intent.PlanID, item.Digest, true, apply); !errors.Is(err, workspace.ErrBusy) {
					t.Fatal("duplicate publication", err)
				}
				if prepared {
					if err := record([]string{"durable"}); err != nil {
						testutil.FailErr(t, "record", err)
					}
				}
				panic("interrupted")
			})
		}()
		if err := d.Close(); err != nil {
			testutil.FailErr(t, "close", err)
		}
		d = workspace.NewDirectory(dir, nil)
		f, err = d.Capture(ctx, r, r.Scope)
		testutil.FailErr(t, "capture", err)
		reviews, _ = f.Reviews(key, reviewBudget{}, proposal)
		ro, _ := f.Reviews(key, reviewBudget{}, nil)
		if _, err := ro.Reconcile(ctx, item.Intent.PlanID, item.Digest, observe); err == nil {
			t.Fatal("read-only altered disposition")
		}
		got, err := reviews.Reconcile(ctx, item.Intent.PlanID, item.Digest, observe)
		if err != nil || prepared && got.State != "applied" || !prepared && got.State != "failed" {
			t.Fatal("bad recovery", err, got)
		}
	}
	defer d.Close()
	r.Roots[0].Authority = "new"
	if _, err := reviews.List(ctx); err == nil {
		t.Fatal("stale list")
	}
	f, err = d.Capture(ctx, r, r.Scope)
	testutil.FailErr(t, "capture", err)
	reviews, _ = f.Reviews(key, reviewBudget{}, proposal)
	list, err := reviews.List(ctx)
	if err != nil || len(list) != 0 {
		t.Fatal("visible after authority change", list, err)
	}
}

// TestRecordsAfterRename stops an approved edit at each point, renames the
// root, and then asks for the outcome as each caller would.
func TestRecordsAfterRename(t *testing.T) {
	type stage struct {
		name             string
		decide, journal  bool // Approve it; name the source operation first.
		committed, clean bool // The source changed; the caller saw the result.
		state            string
		published        int // Publications in all, however often it is retried.
	}
	for _, c := range []stage{
		{name: "awaiting a decision", state: "ready"},
		{name: "stopped before the edit", decide: true, state: "failed"},
		{name: "stopped after the edit", decide: true, journal: true, committed: true, state: "applied", published: 1},
		{name: "stopped with the edit unknown", decide: true, journal: true, state: "partial"},
		{name: "finished", decide: true, journal: true, committed: true, clean: true, state: "applied", published: 1},
	} {
		for _, recovery := range []string{"request", "startup"} {
			t.Run(c.name+"/"+recovery, func(t *testing.T) {
				ctx := t.Context()
				r, dir, d, _, key := reviewFixture(t)
				published := 0
				authority := func(epoch uint64) string {
					return workspace.RootAuthority{Epoch: epoch, Path: "/src", Actor: "worker"}.String()
				}
				open := func(epoch uint64) *workspace.Reviews {
					testutil.FailErr(t, "close", d.Close())
					r.Roots[0].Authority = authority(epoch)
					d = workspace.NewDirectory(dir, nil)
					f, err := d.Capture(ctx, r, r.Scope)
					testutil.FailErr(t, "capture", err)
					reviews, err := f.Reviews(key, reviewBudget{}, func(_ context.Context, in relation.Intent) (relation.Preview, []string, error) {
						return relation.Preview{Digest: "proof", Hunks: []relation.Hunk{{Path: "a.go", End: 1, Original: "X", Replacement: in.Rename[0].NewName, Digest: "source"}}}, []string{"v1"}, nil
					})
					testutil.FailErr(t, "reviews", err)
					return reviews.WithObserve(func(context.Context, string) (bool, bool) { return c.committed, c.committed })
				}
				defer func() { _ = d.Close() }()
				in := relation.Intent{Origin: relation.Origin{SessionID: "session", Agent: "worker", Turn: 1, MessageID: "message", ToolCallID: "call"}, RootID: key, OperationID: "exec", SnapshotID: "exec", PreviewOnly: true, Rename: []relation.Rename{{DefinitionID: "x", NewName: "Y"}}}
				plan, _, err := in.Outbox()
				testutil.FailErr(t, "encode", err)
				in.PlanID = plan
				reviews := open(1)
				item := submitIntent(t, ctx, reviews, in)
				if c.decide {
					func() {
						defer func() { _ = recover() }()
						_, _ = reviews.Decide(ctx, plan, item.Digest, true, func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, record func([]string) error) (int, bool, error) {
							if c.journal {
								testutil.FailErr(t, "record", record([]string{"operation"}))
							}
							if c.committed {
								published++
							}
							if !c.clean {
								panic("stopped")
							}
							return 1, false, nil
						})
					}()
				}
				reviews = open(2)
				if list, err := reviews.List(ctx); err != nil || len(list) != 0 {
					t.Fatalf("a review for the old name is offered: %+v %v", list, err)
				}
				if _, err := reviews.Decide(ctx, plan, item.Digest, true, nil); err == nil {
					t.Fatal("approved under the old name")
				}
				if recovery == "startup" {
					testutil.FailErr(t, "recover", reviews.RecoverPending(ctx))
				}
				for range 2 {
					err = reviews.Enqueue(ctx, in)
				}
				list, listErr := reviews.List(ctx)
				if listErr != nil || len(list) != 1 || list[0].State != c.state {
					t.Fatalf("outcome %+v %v, want %s (enqueue: %v)", list, listErr, c.state, err)
				}
				if (err == nil) != (c.state == "ready" || c.state == "applied") || published != c.published {
					t.Fatalf("enqueue=%v published=%d", err, published)
				}
				if c.state == "ready" && list[0].Digest == item.Digest {
					t.Fatal("the new proposal carries the old approval identity")
				}
			})
		}
	}
}

// TestRenamedRootsReturnReviewSpace fills the review limit under one name.
// Decided records under it make room; an unsettled one never does.
func TestRenamedRootsReturnReviewSpace(t *testing.T) {
	ctx := t.Context()
	r, dir, d, _, key := reviewFixture(t)
	defer func() { _ = d.Close() }()
	open := func(epoch uint64) *workspace.Reviews {
		testutil.FailErr(t, "close", d.Close())
		r.Roots[0].Authority = workspace.RootAuthority{Epoch: epoch, Path: "/src", Actor: "worker"}.String()
		d = workspace.NewDirectory(dir, nil)
		f, err := d.Capture(ctx, r, r.Scope)
		testutil.FailErr(t, "capture", err)
		reviews, err := f.Reviews(key, reviewBudget{}, func(_ context.Context, in relation.Intent) (relation.Preview, []string, error) {
			return relation.Preview{Digest: "proof", Hunks: []relation.Hunk{{Path: "a.go", End: 1, Original: "X", Replacement: in.Rename[0].NewName, Digest: "source"}}}, []string{"v1"}, nil
		})
		testutil.FailErr(t, "reviews", err)
		return reviews
	}
	statement := 0
	request := func() relation.Intent {
		statement++
		in := relation.Intent{Origin: relation.Origin{SessionID: "session", Agent: "worker", Turn: 1, MessageID: "message", ToolCallID: "call"}, RootID: key, OperationID: "exec", SnapshotID: "exec", PreviewOnly: true, Rename: []relation.Rename{{DefinitionID: fmt.Sprint(statement), NewName: "Y"}}}
		plan, _, err := in.Outbox()
		testutil.FailErr(t, "encode", err)
		in.PlanID = plan
		return in
	}
	reviews := open(1)
	unsettled := submitIntent(t, ctx, reviews, request())
	func() {
		defer func() { _ = recover() }()
		_, _ = reviews.Decide(ctx, unsettled.Intent.PlanID, unsettled.Digest, true, func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, record func([]string) error) (int, bool, error) {
			testutil.FailErr(t, "record", record([]string{"operation"}))
			panic("stopped")
		})
	}()
	reviews = open(1)
	for statement < 1000 {
		if err := reviews.Enqueue(ctx, request()); err != nil {
			if !errors.Is(err, shell.ErrQuota) {
				testutil.FailErr(t, "enqueue", err)
			}
			break
		}
	}
	reviews = open(2)
	testutil.FailErr(t, "a new request after the rename", reviews.Enqueue(ctx, request()))
	testutil.FailErr(t, "settle", reviews.WithObserve(func(context.Context, string) (bool, bool) { return true, true }).RecoverPending(ctx))
	list, err := reviews.List(ctx)
	if err != nil || len(list) != 2 {
		t.Fatal(list, err)
	}
	for _, item := range list {
		if item.Intent.PlanID == unsettled.Intent.PlanID && item.State != "applied" {
			t.Fatalf("lost an edit that was made: %+v", item)
		}
	}
}

type reviewBudget struct{}

func (reviewBudget) Reserve(context.Context, string, int64) (func(), error) { return func() {}, nil }
