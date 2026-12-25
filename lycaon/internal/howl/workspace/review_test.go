package workspace_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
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
func enqueue(ctx context.Context, reviews *workspace.Reviews, in relation.Intent) error {
	return reviews.Enqueue(ctx, []relation.Intent{in})[in.PlanID]
}

func submitIntent(t *testing.T, ctx context.Context, reviews *workspace.Reviews, in relation.Intent) workspace.Review {
	t.Helper()
	if err := enqueue(ctx, reviews, in); err != nil {
		testutil.FailErr(t, "enqueue", err)
	}
	list, err := reviews.List(ctx)
	if err != nil || len(list) == 0 || list[0].State != workspace.ReviewReady || list[0].Digest == "" || list[0].Intent.PlanID != in.PlanID || list[0].Intent.Origin != in.Origin {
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
		return relation.Preview{Digest: "proof", Hunks: []relation.Hunk{{Path: "a.go", Start: 0, End: 1, Original: "X", Replacement: in.Rename.NewName, Digest: "source"}}}, []string{base}, failure
	}
	reviews, err := f.Reviews(key, reviewBudget{}, proposal)
	testutil.FailErr(t, "reviews", err)
	newIntent := func(name string) relation.Intent {
		in := relation.Intent{Origin: relation.Origin{SessionID: "session", Agent: "worker", Turn: 1, MessageID: "message", ToolCallID: "call"}, RootID: key, OperationID: "exec", SnapshotID: "exec", PreviewOnly: true, Rename: &relation.Rename{DefinitionID: "x", NewName: name}}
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
		if err := enqueue(ctx, reviews, changed); err == nil || calls != 1 {
			t.Fatal("accepted reattribution", changed.Origin, err)
		}
	}
	if err := enqueue(ctx, reviews, first.Intent); err != nil || calls != 1 {
		t.Fatal("replayed intent", err, calls)
	}
	second := submit("Z")
	c, err := reviews.Catalog(ctx, key)
	if err != nil || len(c["edit_hunks"]) != 2 || c["edit_plans"][1][5] != "canceled" {
		t.Fatal("missing supersession", c, err)
	}
	publications := 0
	apply := func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, prepared func([]string) error) ([]workspace.FileResult, error) {
		if err := prepared([]string{"journal"}); err != nil {
			return nil, err
		}
		if !errors.Is(d.Close(), workspace.ErrBusy) {
			t.Fatal("cleared during review")
		}
		publications++
		return []workspace.FileResult{workspace.FileSaved}, nil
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
	if ended, err := reviews.Decide(ctx, second.Intent.PlanID, second.Digest, true, apply); err != nil || ended.State != workspace.ReviewFailed || ended.Reason != relation.ReasonSourceChanged {
		t.Fatal("edited after review", ended, err)
	}
	third := submit("W")
	ro, _ := f.Reviews(key, reviewBudget{}, nil)
	if _, err := ro.Decide(ctx, third.Intent.PlanID, third.Digest, true, apply); err == nil || publications != 0 {
		t.Fatal("read-only apply")
	}
	for i := 0; i < 2; i++ {
		result, err := reviews.Decide(ctx, third.Intent.PlanID, third.Digest, true, apply)
		if err != nil || result.State != workspace.ReviewApplied || publications != 1 || len(result.JournalIDs) != 1 {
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
	result, err := reviews.Decide(ctx, fourth.Intent.PlanID, fourth.Digest, true, func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, prepared func([]string) error) ([]workspace.FileResult, error) {
		if err := prepared([]string{"next"}); err != nil {
			testutil.FailErr(t, "prepared", err)
		}
		return []workspace.FileResult{workspace.FileUnknown}, context.Canceled
	})
	if err != nil || result.State != workspace.ReviewUnconfirmed || result.Reason != relation.ReasonInspectSourceLedger {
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
			_, _ = reviews.Decide(ctx, item.Intent.PlanID, item.Digest, true, func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, record func([]string) error) ([]workspace.FileResult, error) {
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
		if err != nil || prepared && got.State != workspace.ReviewApplied || !prepared && got.State != workspace.ReviewFailed {
			t.Fatal("bad recovery", err, got)
		}
	}
	defer d.Close()
	before := proposalStates(t, reviews)
	r.Roots[0].Authority = "new"
	if _, err := reviews.List(ctx); err == nil {
		t.Fatal("stale list")
	}
	f, err = d.Capture(ctx, r, r.Scope)
	testutil.FailErr(t, "capture", err)
	reviews, _ = f.Reviews(key, reviewBudget{}, proposal)
	if after := proposalStates(t, reviews); len(before) == 0 || !maps.Equal(before, after) {
		t.Fatalf("proposals %v became %v with the caller's authority", before, after)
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
						return relation.Preview{Digest: "proof", Hunks: []relation.Hunk{{Path: "a.go", End: 1, Original: "X", Replacement: in.Rename.NewName, Digest: "source"}}}, []string{"v1"}, nil
					})
					testutil.FailErr(t, "reviews", err)
					return reviews.WithObserve(func(context.Context, string) (bool, bool) { return c.committed, c.committed })
				}
				defer func() { _ = d.Close() }()
				in := relation.Intent{Origin: relation.Origin{SessionID: "session", Agent: "worker", Turn: 1, MessageID: "message", ToolCallID: "call"}, RootID: key, OperationID: "exec", SnapshotID: "exec", PreviewOnly: true, Rename: &relation.Rename{DefinitionID: "x", NewName: "Y"}}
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
			return relation.Preview{Digest: "proof", Hunks: []relation.Hunk{{Path: "a.go", End: 1, Original: "X", Replacement: in.Rename.NewName, Digest: "source"}}}, []string{"v1"}, nil
		})
		testutil.FailErr(t, "reviews", err)
		return reviews
	}
	statement := 0
	request := func() relation.Intent {
		statement++
		in := relation.Intent{Origin: relation.Origin{SessionID: "session", Agent: "worker", Turn: 1, MessageID: "message", ToolCallID: "call"}, RootID: key, OperationID: "exec", SnapshotID: "exec", PreviewOnly: true, Rename: &relation.Rename{DefinitionID: fmt.Sprint(statement), NewName: "Y"}}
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

// Only a source that was read and differs ends an approval. Any other answer
// about the source leaves it ready, and it still applies afterwards.
func TestReviewEndsOnlyWhenTheSourceChanged(t *testing.T) {
	ctx := t.Context()
	r, _, d, f, key := reviewFixture(t)
	defer d.Close()
	var answer error
	var reason relation.ReviewReason
	reviews, err := f.Reviews(key, reviewBudget{}, func(_ context.Context, in relation.Intent) (relation.Preview, []string, error) {
		if answer != nil || reason != "" {
			return relation.Preview{Reason: reason}, nil, answer
		}
		return relation.Preview{Digest: "proof", Hunks: []relation.Hunk{{Path: "a.go", End: 1, Original: "X", Replacement: in.Rename.NewName, Digest: "source"}}}, []string{"base"}, nil
	})
	testutil.FailErr(t, "reviews", err)
	number := 0
	submit := func() workspace.Review {
		number++
		in := relation.Intent{Origin: relation.Origin{SessionID: "session", Agent: "worker", Turn: 1, MessageID: "message", ToolCallID: "call"}, RootID: key, OperationID: "exec", Statement: 1, Ordinal: number, SnapshotID: "exec", Rename: &relation.Rename{DefinitionID: "x", NewName: fmt.Sprintf("Y%d", number)}}
		id, _, err := in.Outbox()
		testutil.FailErr(t, "encode", err)
		in.PlanID = id
		return submitIntent(t, ctx, reviews, in)
	}
	publish := func(failure error, journaled bool) workspace.Publish {
		return func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, prepared func([]string) error) ([]workspace.FileResult, error) {
			if journaled {
				testutil.FailErr(t, "prepare", prepared([]string{"journal"}))
			}
			if failure != nil {
				return nil, failure
			}
			return []workspace.FileResult{workspace.FileSaved}, nil
		}
	}
	apply := func(item workspace.Review, p workspace.Publish) (workspace.Review, error) {
		return reviews.Decide(ctx, item.Intent.PlanID, item.Digest, true, p)
	}
	open := []error{workspace.ErrUnreadable, workspace.ErrBusy}
	for _, why := range relation.ReviewReasonUndecidedValues() {
		open = append(open, &workspace.SourceError{Reason: why})
	}
	stillReady := func(item workspace.Review, step string, err, want error) {
		t.Helper()
		if !errors.Is(err, want) || errors.Is(err, workspace.ErrStale) {
			t.Errorf("%s with %v answered %v", step, want, err)
		}
		if done, err := apply(item, publish(nil, true)); err != nil || done.State != workspace.ReviewApplied {
			t.Errorf("after %s with %v: %+v, %v", step, want, done, err)
		}
	}
	for _, want := range open {
		item := submit()
		answer = want
		_, err := reviews.Inspect(ctx, item.Intent.PlanID, item.Digest)
		if !errors.Is(err, want) {
			t.Errorf("inspection with %v answered %v", want, err)
		}
		_, err = apply(item, publish(nil, true))
		answer = nil
		stillReady(item, "decision", err, want)
		for _, journaled := range []bool{false, true} {
			item = submit()
			_, err = apply(item, publish(want, journaled))
			stillReady(item, "publication", err, want)
		}
	}
	for _, why := range relation.ReviewReasonUndecidedValues() {
		item := submit()
		reason = why
		_, err := apply(item, publish(nil, true))
		reason = ""
		var refused *workspace.SourceError
		if !errors.As(err, &refused) {
			t.Fatalf("%s answered %v", why, err)
		}
		stillReady(item, string(why), err, refused)
	}
	item := submit()
	answer = workspace.ErrSourceChanged
	ended, err := apply(item, publish(nil, true))
	answer = nil
	if err != nil || ended.State != workspace.ReviewFailed || ended.Reason != relation.ReasonSourceChanged {
		t.Errorf("changed source: %+v, %v", ended, err)
	}
	item = submit()
	answer = workspace.ErrSourceChanged
	ended, err = reviews.Inspect(ctx, item.Intent.PlanID, item.Digest)
	answer = nil
	if err != nil || ended.State != workspace.ReviewFailed || ended.Reason != relation.ReasonSourceChanged {
		t.Errorf("inspection of a changed source: %+v, %v", ended, err)
	}
	if again, err := apply(item, publish(nil, true)); err != nil || again.State != workspace.ReviewFailed {
		t.Errorf("a proposal that ended at its inspection was published: %+v, %v", again, err)
	}
	item = submit()
	if ended, err = apply(item, publish(workspace.ErrSourceChanged, true)); err != nil || ended.State != workspace.ReviewFailed {
		t.Errorf("source changed during publication: %+v, %v", ended, err)
	}
	if again, err := apply(item, publish(nil, true)); err != nil || again.State != workspace.ReviewFailed {
		t.Errorf("an ended approval was published: %+v, %v", again, err)
	}

	// A state that could not be saved is no answer. Where files may have
	// changed, the change may be saved.
	granted := r.Roots[0].Authority
	for _, end := range []struct {
		result  workspace.FileResult
		failure error
		want    shell.ErrorKind
	}{
		{workspace.FileSaved, nil, shell.Uncertain},
		{workspace.FileSaved, context.Canceled, shell.Uncertain},
		{workspace.FileUnknown, workspace.ErrSourceChanged, shell.Uncertain},
		{workspace.FileNotSaved, workspace.ErrSourceChanged, shell.Stale},
	} {
		item = submit()
		ended, err := apply(item, func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, prepared func([]string) error) ([]workspace.FileResult, error) {
			testutil.FailErr(t, "prepare", prepared([]string{"journal"}))
			r.Roots[0].Authority = "revoked"
			return []workspace.FileResult{end.result}, end.failure
		})
		if shell.Kind(err) != end.want || ended.State != "" {
			t.Errorf("unsaved end %+v answered %q, %v", end, ended.State, err)
		}
		r.Roots[0].Authority = granted
	}
}

// What became of each file decides the end, whether the publication or a later
// check says it: a known result is final and an unknown one can be checked.
func TestReviewEndNamesWhatBecameOfEachFile(t *testing.T) {
	ctx := t.Context()
	_, _, d, f, key := reviewFixture(t)
	defer d.Close()
	files := []string{"a.go", "b.go"}
	reviews, err := f.Reviews(key, reviewBudget{}, func(_ context.Context, in relation.Intent) (relation.Preview, []string, error) {
		p := relation.Preview{Digest: "proof"}
		for _, path := range files {
			for start := range 2 {
				p.Hunks = append(p.Hunks, relation.Hunk{Path: path, Start: start, End: start + 1, Original: "X", Replacement: in.Rename.NewName, Digest: path})
			}
		}
		return p, []string{"base a", "base b"}, nil
	})
	testutil.FailErr(t, "reviews", err)
	number := 0
	publish := func(results []workspace.FileResult) workspace.Review {
		t.Helper()
		number++
		in := relation.Intent{Origin: relation.Origin{SessionID: "session", Agent: "worker", Turn: 1, MessageID: "message", ToolCallID: "call"}, RootID: key, OperationID: "exec", Statement: 1, Ordinal: number, SnapshotID: "exec", Rename: &relation.Rename{DefinitionID: "x", NewName: fmt.Sprintf("Y%d", number)}}
		in.PlanID, _, err = in.Outbox()
		testutil.FailErr(t, "encode", err)
		item := submitIntent(t, ctx, reviews, in)
		item, err = reviews.Decide(ctx, in.PlanID, item.Digest, true, func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, prepared func([]string) error) ([]workspace.FileResult, error) {
			testutil.FailErr(t, "prepare", prepared(files))
			return results, workspace.ErrSourceChanged
		})
		testutil.FailErr(t, "decide", err)
		return item
	}
	check := func(route string, results []workspace.FileResult, item workspace.Review) {
		t.Helper()
		var outcomes []workspace.Outcome
		for i, path := range files {
			outcomes = append(outcomes, workspace.Outcome{Path: path, Result: results[i]})
		}
		want := workspace.ReviewPartial
		switch {
		case slices.Contains(results, workspace.FileUnknown):
			want = workspace.ReviewUnconfirmed
		case !slices.Contains(results, workspace.FileNotSaved):
			want, outcomes = workspace.ReviewApplied, nil
		case !slices.Contains(results, workspace.FileSaved):
			want, outcomes = workspace.ReviewFailed, nil
		}
		listed, err := reviews.List(ctx)
		testutil.FailErr(t, "list", err)
		for from, got := range map[string]workspace.Review{route: item, route + " saved": listed[0]} {
			if got.State != want || !slices.Equal(got.Outcomes(), outcomes) {
				t.Errorf("%s of %v ended %q with %v, want %q with %v", from, results, got.State, got.Outcomes(), want, outcomes)
			}
		}
		if item.State.Offers(workspace.ActionReconcile) != (want == workspace.ReviewUnconfirmed) {
			t.Errorf("%s of %v offers %v", route, results, item.State.Actions())
		}
	}
	for _, first := range workspace.AllFileResultValues() {
		for _, second := range workspace.AllFileResultValues() {
			results := []workspace.FileResult{first, second}
			check("publication", results, publish(results))
			open := publish([]workspace.FileResult{workspace.FileUnknown, workspace.FileUnknown})
			checked, err := reviews.Reconcile(ctx, open.Intent.PlanID, open.Digest, func(_ context.Context, id string) (bool, bool) {
				result := results[slices.Index(files, id)]
				return result == workspace.FileSaved, result != workspace.FileUnknown
			})
			testutil.FailErr(t, "reconcile", err)
			check("check", results, checked)
		}
	}
}

// Saved data that contradicts itself stays that way, so it is reported as
// damage and never as a read worth trying again.
func TestContradictoryLedgerIsDamage(t *testing.T) {
	ledger := func(dir string) string { return filepath.Join(dir, "bindings.sqlite") }
	execute := func(statement string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			db, err := sql.Open("sqlite", ledger(dir))
			testutil.FailErr(t, "open ledger", err)
			result, err := db.ExecContext(t.Context(), statement)
			testutil.FailErr(t, "change ledger", errors.Join(err, db.Close()))
			if n, err := result.RowsAffected(); err != nil || n == 0 {
				t.Fatalf("%s changed %d rows, %v", statement, n, err)
			}
		}
	}
	for name, damage := range map[string]func(*testing.T, string){
		"namespace":               execute("UPDATE namespaces SET name='other'"),
		"generation":              execute("UPDATE generations SET epoch=epoch+1000"),
		"proposal":                execute("UPDATE reviews SET payload=CAST('{}' AS BLOB)"),
		"state of an SQL command": execute(`UPDATE reviews SET state='authorized',payload=CAST(replace(payload,'"State":"ready"','"State":"authorized"') AS BLOB)`),
		"reason without an end":   execute(`UPDATE reviews SET payload=CAST(replace(payload,'"State":"ready","Reason":""','"State":"ready","Reason":"source_changed"') AS BLOB)`),
		"reason of another state": execute(`UPDATE reviews SET state='failed',payload=CAST(replace(payload,'"State":"ready","Reason":""','"State":"failed","Reason":"unsafe_rename"') AS BLOB)`),
		"no content": func(t *testing.T, dir string) {
			testutil.FailErr(t, "empty ledger", os.Truncate(ledger(dir), 0))
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			r, dir, d, f, key := reviewFixture(t)
			propose := func(context.Context, relation.Intent) (relation.Preview, []string, error) {
				return relation.Preview{Digest: "proof", Hunks: []relation.Hunk{{Path: "a.go", End: 1, Original: "X", Replacement: "Y", Digest: "source"}}}, []string{"base"}, nil
			}
			reviews, err := f.Reviews(key, reviewBudget{}, propose)
			testutil.FailErr(t, "reviews", err)
			in := relation.Intent{Origin: relation.Origin{SessionID: "session", Agent: "worker", Turn: 1, MessageID: "message", ToolCallID: "call"}, RootID: key, OperationID: "exec", Statement: 1, Ordinal: 1, SnapshotID: "exec", Rename: &relation.Rename{DefinitionID: "x", NewName: "Y"}}
			in.PlanID, _, err = in.Outbox()
			testutil.FailErr(t, "encode", err)
			submitIntent(t, ctx, reviews, in)
			testutil.FailErr(t, "close", d.Close())
			damage(t, dir)
			again := workspace.NewDirectory(dir, nil)
			defer func() { _ = again.Close() }()
			f, err = again.Capture(ctx, r, r.Scope)
			if err == nil {
				reviews, err = f.Reviews(key, reviewBudget{}, propose)
				testutil.FailErr(t, "reviews", err)
				_, err = reviews.List(ctx)
			}
			if shell.Kind(err) != shell.Recovery {
				t.Errorf("answered %v", err)
			}
		})
	}
}
