package workspace_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

func twoFileProposal(t *testing.T, key, newName string) (relation.Intent, workspace.Propose) {
	t.Helper()
	intent := relation.Intent{
		Origin:      relation.Origin{SessionID: "session", Agent: "worker", Turn: 1, MessageID: "message", ToolCallID: "call"},
		RootID:      key,
		OperationID: "exec",
		Statement:   1,
		Ordinal:     1,
		SnapshotID:  "snap-1",
		Rename:      &relation.Rename{DefinitionID: "def-" + newName, NewName: newName},
	}
	id, _, err := intent.Outbox()
	testutil.FailErr(t, "encode intent", err)
	intent.PlanID = id
	propose := func(_ context.Context, _ relation.Intent) (relation.Preview, []string, error) {
		return relation.Preview{
			Digest: "proof",
			Hunks: []relation.Hunk{
				{Path: "a.go", Start: 0, End: 6, Original: "Before", Replacement: newName, Digest: "source-a"},
				{Path: "b.go", Start: 0, End: 6, Original: "Before", Replacement: newName, Digest: "source-b"},
			},
		}, []string{"base-a", "base-b"}, nil
	}
	return intent, propose
}

// TestReconcileKeepsRecordedCertainResults verifies that stopping at the first
// file with FileUnknown records the untouched second file as FileNotSaved and
// subsequent Reconcile calls never overwrite certain recorded outcomes or query
// their journals.
func TestReconcileKeepsRecordedCertainResults(t *testing.T) {
	ctx := t.Context()
	_, _, d, f, key := reviewFixture(t)
	t.Cleanup(func() { testutil.FailErr(t, "close", d.Close()) })

	ids := []string{"first-op", "second-op"}
	intent, propose := twoFileProposal(t, key, "After")
	reviews, err := f.Reviews(key, reviewBudget{}, propose)
	testutil.FailErr(t, "reviews", err)
	item := submitIntent(t, ctx, reviews, intent)

	// Stop at the first file with FileUnknown; second file was not tried (FileNotSaved).
	got, err := reviews.Decide(ctx, item.Intent.PlanID, item.Digest, true, func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, prepared func([]string) error) ([]workspace.FileResult, error) {
		testutil.FailErr(t, "prepared", prepared(ids))
		return []workspace.FileResult{workspace.FileUnknown, workspace.FileNotSaved}, errors.New("interrupted on first file")
	})
	testutil.FailErr(t, "decide", err)
	if got.State != workspace.ReviewUnconfirmed || !slices.Equal(got.Results, []workspace.FileResult{workspace.FileUnknown, workspace.FileNotSaved}) {
		t.Fatalf("after decide: state=%q results=%v", got.State, got.Results)
	}

	// First check: lookup for first file fails/unsettled. Second file must NOT be queried and must stay FileNotSaved.
	var queried []string
	checked1, err := reviews.Reconcile(ctx, item.Intent.PlanID, item.Digest, func(_ context.Context, id string) (bool, bool) {
		queried = append(queried, id)
		return false, false
	})
	testutil.FailErr(t, "reconcile 1", err)
	if !slices.Equal(queried, []string{ids[0]}) {
		t.Fatalf("reconcile 1 queried %v, want only [%s]", queried, ids[0])
	}
	if checked1.State != workspace.ReviewUnconfirmed || !slices.Equal(checked1.Results, []workspace.FileResult{workspace.FileUnknown, workspace.FileNotSaved}) {
		t.Fatalf("after reconcile 1: state=%q results=%v", checked1.State, checked1.Results)
	}

	// Second check: first file settles as saved. Second file still must NOT be
	// queried and stays FileNotSaved -> ReviewPartial.
	queried = nil
	checked2, err := reviews.Reconcile(ctx, item.Intent.PlanID, item.Digest, func(_ context.Context, id string) (bool, bool) {
		queried = append(queried, id)
		return true, true
	})
	testutil.FailErr(t, "reconcile 2", err)
	if !slices.Equal(queried, []string{ids[0]}) {
		t.Fatalf("reconcile 2 queried %v, want only [%s]", queried, ids[0])
	}
	if checked2.State != workspace.ReviewPartial || !slices.Equal(checked2.Results, []workspace.FileResult{workspace.FileSaved, workspace.FileNotSaved}) {
		t.Fatalf("after reconcile 2: state=%q results=%v", checked2.State, checked2.Results)
	}
}

// TestReconcileCheckingTwiceAndTransientLookupFailurePreservesSavedFiles
// verifies that a file already known to be saved is never downgraded to unknown
// when a later check runs or another lookup fails once.
func TestReconcileCheckingTwiceAndTransientLookupFailurePreservesSavedFiles(t *testing.T) {
	ctx := t.Context()
	_, _, d, f, key := reviewFixture(t)
	t.Cleanup(func() { testutil.FailErr(t, "close", d.Close()) })

	intent, propose := twoFileProposal(t, key, "AfterTwice")
	reviews, err := f.Reviews(key, reviewBudget{}, propose)
	testutil.FailErr(t, "reviews", err)
	item := submitIntent(t, ctx, reviews, intent)

	ids := []string{"disk-a", "editor/ed-b"}
	got, err := reviews.Decide(ctx, item.Intent.PlanID, item.Digest, true, func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, prepared func([]string) error) ([]workspace.FileResult, error) {
		testutil.FailErr(t, "prepared", prepared(ids))
		return []workspace.FileResult{workspace.FileUnknown, workspace.FileUnknown}, errors.New("lost status")
	})
	testutil.FailErr(t, "decide", err)
	if got.State != workspace.ReviewUnconfirmed {
		t.Fatalf("state=%q want unconfirmed", got.State)
	}

	// First check: first file settles as saved, second lookup fails once.
	var queried []string
	r1, err := reviews.Reconcile(ctx, item.Intent.PlanID, item.Digest, func(_ context.Context, id string) (bool, bool) {
		queried = append(queried, id)
		if id == ids[0] {
			return true, true
		}
		return false, false
	})
	testutil.FailErr(t, "reconcile 1", err)
	if !slices.Equal(queried, ids) {
		t.Fatalf("reconcile 1 queried %v, want %v", queried, ids)
	}
	if r1.State != workspace.ReviewUnconfirmed || !slices.Equal(r1.Results, []workspace.FileResult{workspace.FileSaved, workspace.FileUnknown}) {
		t.Fatalf("after reconcile 1: state=%q results=%v", r1.State, r1.Results)
	}

	// Second check: first file must NOT be queried again (even though its lookup
	// would now fail); second settles as not saved.
	queried = nil
	r2, err := reviews.Reconcile(ctx, item.Intent.PlanID, item.Digest, func(_ context.Context, id string) (bool, bool) {
		queried = append(queried, id)
		if id == ids[0] {
			return false, false
		}
		return false, true
	})
	testutil.FailErr(t, "reconcile 2", err)
	if !slices.Equal(queried, []string{ids[1]}) {
		t.Fatalf("reconcile 2 queried %v, want only [%s]", queried, ids[1])
	}
	if r2.State != workspace.ReviewPartial || !slices.Equal(r2.Results, []workspace.FileResult{workspace.FileSaved, workspace.FileNotSaved}) {
		t.Fatalf("after reconcile 2: state=%q results=%v", r2.State, r2.Results)
	}
}

// TestReconcileAfterMidPublishRestartQueriesAllUnrecordedFiles verifies that
// when the engine ends while publishing (ReviewApplying with no recorded
// Results), reopening and reconciling queries every journal ID and settles
// cleanly.
func TestReconcileAfterMidPublishRestartQueriesAllUnrecordedFiles(t *testing.T) {
	ctx := t.Context()
	r, dir, d, f, key := reviewFixture(t)

	intent, propose := twoFileProposal(t, key, "AfterRestart")
	reviews, err := f.Reviews(key, reviewBudget{}, propose)
	testutil.FailErr(t, "reviews", err)
	item := submitIntent(t, ctx, reviews, intent)

	ids := []string{"disk-r", "editor/ed-r"}
	// Simulate process death right after prepared(ids) saved ReviewApplying with no Results.
	func() {
		defer func() { _ = recover() }()
		_, _ = reviews.Decide(ctx, item.Intent.PlanID, item.Digest, true, func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, prepared func([]string) error) ([]workspace.FileResult, error) {
			testutil.FailErr(t, "prepared", prepared(ids))
			panic("simulated crash mid-publish")
		})
	}()
	testutil.FailErr(t, "close before restart", d.Close())

	// Reopen a fresh Directory on the same folder.
	reopened := workspace.NewDirectory(dir, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close reopened", reopened.Close()) })
	f2, err := reopened.Capture(ctx, r, r.Scope)
	testutil.FailErr(t, "capture reopened", err)
	reviews2, err := f2.Reviews(key, reviewBudget{}, propose)
	testutil.FailErr(t, "reviews reopened", err)

	var queried []string
	settled, err := reviews2.Reconcile(ctx, item.Intent.PlanID, item.Digest, func(_ context.Context, id string) (bool, bool) {
		queried = append(queried, id)
		if id == ids[0] {
			return true, true
		}
		// Editor file had no receipt -> (false, true) proves not saved.
		return false, true
	})
	testutil.FailErr(t, "reconcile after restart", err)
	if !slices.Equal(queried, ids) {
		t.Fatalf("reconcile after restart queried %v, want %v", queried, ids)
	}
	if settled.State != workspace.ReviewPartial || !slices.Equal(settled.Results, []workspace.FileResult{workspace.FileSaved, workspace.FileNotSaved}) {
		t.Fatalf("after restart reconcile: state=%q results=%v", settled.State, settled.Results)
	}
}
