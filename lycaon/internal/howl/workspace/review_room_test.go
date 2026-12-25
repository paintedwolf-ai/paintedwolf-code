package workspace_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

func renameIntent(t *testing.T, key, definition, name string) relation.Intent {
	t.Helper()
	in := relation.Intent{RootID: key, OperationID: "op", Statement: 1, Ordinal: 1, SnapshotID: "s", Rename: &relation.Rename{DefinitionID: definition, NewName: name}}
	id, _, err := in.Outbox()
	testutil.FailErr(t, "encode", err)
	in.PlanID = id
	return in
}

func smallEdit(_ context.Context, in relation.Intent) (relation.Preview, []string, error) {
	return relation.Preview{Digest: "proof", Hunks: []relation.Hunk{{Path: "a.go", Start: 0, End: 1, Original: "X", Replacement: in.Rename.NewName, Digest: "source"}}}, []string{"v1"}, nil
}

func proposalStates(t *testing.T, reviews *workspace.Reviews) map[string]workspace.ReviewState {
	t.Helper()
	items, err := reviews.List(t.Context())
	testutil.FailErr(t, "list", err)
	states := map[string]workspace.ReviewState{}
	for _, item := range items {
		states[item.Intent.PlanID] = item.State
	}
	return states
}

// Undecided proposals keep their room and a further request is refused before
// it commits. Settled ones never refuse a request and never cost another its
// place.
func TestProposalRoomBelongsToWhatIsUndecided(t *testing.T) {
	ctx := t.Context()
	_, _, d, f, key := reviewFixture(t)
	defer d.Close()
	reviews, err := f.Reviews(key, reviewBudget{}, smallEdit)
	testutil.FailErr(t, "reviews", err)
	var first []relation.Intent
	for i := range 128 {
		first = append(first, renameIntent(t, key, fmt.Sprint("first-", i), "Y"))
	}
	testutil.FailErr(t, "admit up to the limit", reviews.Admit(ctx, first))
	if left := reviews.Enqueue(ctx, first); len(left) != 0 {
		t.Fatal(left)
	}
	next := renameIntent(t, key, "next", "Y")
	if err := reviews.Admit(ctx, []relation.Intent{next}); !errors.Is(err, workspace.ErrReviewsFull) || shell.Kind(err) != shell.ReviewsFull {
		t.Fatalf("admitted without room: %v", err)
	}
	items, err := reviews.List(ctx)
	testutil.FailErr(t, "list", err)
	declined := items[len(items)-1]
	if _, err := reviews.Decide(ctx, declined.Intent.PlanID, declined.Digest, false, nil); err != nil {
		testutil.FailErr(t, "decline", err)
	}
	testutil.FailErr(t, "admit after a decision", reviews.Admit(ctx, []relation.Intent{next}))
	testutil.FailErr(t, "store after a decision", enqueue(ctx, reviews, next))
	states := proposalStates(t, reviews)
	if len(states) != 128 || states[next.PlanID] != "ready" || states[declined.Intent.PlanID] != "" {
		t.Fatalf("%d proposals, next=%q declined=%q", len(states), states[next.PlanID], states[declined.Intent.PlanID])
	}
}

// History gives way oldest first, a request still held by its database is
// recognized whatever its proposal became, and history nobody needs the room
// of stays.
func TestSettledProposalsGiveWayOldestFirst(t *testing.T) {
	ctx := t.Context()
	_, _, d, f, key := reviewFixture(t)
	defer d.Close()
	prepared := 0
	reviews, err := f.Reviews(key, reviewBudget{}, func(_ context.Context, in relation.Intent) (relation.Preview, []string, error) {
		prepared++
		return relation.Preview{Reason: relation.ReasonUnsafeRename}, nil, nil
	})
	testutil.FailErr(t, "reviews", err)
	var held []relation.Intent
	for i := range 130 {
		held = append(held, renameIntent(t, key, fmt.Sprint("d", i), "Y"))
	}
	if left := reviews.Enqueue(ctx, held[:128]); len(left) != 0 || len(proposalStates(t, reviews)) != 128 {
		t.Fatal("history was dropped while there was room", left)
	}
	// The first request's row is still in the database's outbox.
	waiting := []relation.Intent{held[0], held[128], held[129]}
	if left := reviews.Enqueue(ctx, waiting); len(left) != 0 {
		t.Fatal(left)
	}
	states := proposalStates(t, reviews)
	var gone []int
	for i, in := range held {
		if states[in.PlanID] == "" {
			gone = append(gone, i)
		}
	}
	if !slices.Equal(gone, []int{1, 2}) || prepared != 130 {
		t.Fatalf("gone %v, prepared %d", gone, prepared)
	}
}

// Whether a request is settled follows from what the source answered. No
// answer leaves it waiting, for as long as that lasts.
func TestUnansweredRequestStaysWaiting(t *testing.T) {
	for _, tc := range []struct {
		cause  error
		state  workspace.ReviewState
		reason relation.ReviewReason
	}{
		{workspace.ErrBusy, "pending", ""},
		{workspace.ErrUnreadable, "pending", ""},
		{shell.ErrQuota, "pending", ""},
		{errors.New("read stopped"), "pending", ""},
		{graph.ErrRevoked, "pending", ""},
		{workspace.ErrStale, "failed", "cannot_validate_source"},
		{workspace.ErrUnavailable, "failed", "cannot_validate_source"},
	} {
		t.Run(string(shell.Kind(tc.cause)), func(t *testing.T) {
			ctx := t.Context()
			_, _, d, f, key := reviewFixture(t)
			defer d.Close()
			cause := tc.cause
			reviews, err := f.Reviews(key, reviewBudget{}, func(ctx context.Context, in relation.Intent) (relation.Preview, []string, error) {
				if cause != nil {
					return relation.Preview{}, nil, cause
				}
				return smallEdit(ctx, in)
			})
			testutil.FailErr(t, "reviews", err)
			in := renameIntent(t, key, "x", "Y")
			for range 3 {
				err := enqueue(ctx, reviews, in)
				if waits := tc.state == "pending"; waits != errors.Is(err, tc.cause) || !waits && err != nil {
					t.Fatalf("ask again: %v", err)
				}
				if got := proposalStates(t, reviews)[in.PlanID]; got != tc.state {
					t.Fatalf("state %q", got)
				}
			}
			cause = nil
			testutil.FailErr(t, "answered", enqueue(ctx, reviews, in))
			items, err := reviews.List(ctx)
			testutil.FailErr(t, "list", err)
			if tc.state == "pending" && items[0].State != "ready" || tc.state == "failed" && (items[0].State != "failed" || items[0].Reason != tc.reason) {
				t.Fatalf("%+v", items[0])
			}
		})
	}
}

// The newest request for a target wins, whichever could be prepared first.
func TestLatePreparationDoesNotReplaceNewerProposal(t *testing.T) {
	ctx := t.Context()
	_, _, d, f, key := reviewFixture(t)
	defer d.Close()
	older, newer := renameIntent(t, key, "x", "Older"), renameIntent(t, key, "x", "Newer")
	blocked := true
	reviews, err := f.Reviews(key, reviewBudget{}, func(ctx context.Context, in relation.Intent) (relation.Preview, []string, error) {
		if blocked && in.PlanID == older.PlanID {
			return relation.Preview{}, nil, workspace.ErrBusy
		}
		return smallEdit(ctx, in)
	})
	testutil.FailErr(t, "reviews", err)
	both := []relation.Intent{older, newer}
	if left := reviews.Enqueue(ctx, both); len(left) != 1 || left[older.PlanID] == nil {
		t.Fatal(left)
	}
	blocked = false
	if left := reviews.Enqueue(ctx, both); len(left) != 0 {
		t.Fatal(left)
	}
	if states := proposalStates(t, reviews); states[older.PlanID] != "canceled" || states[newer.PlanID] != "ready" {
		t.Fatal(states)
	}
}

// A waiting request takes room, so a person can cancel it. It is then settled
// for the database that asked, and nothing prepares it again.
func TestWaitingRequestCanBeCanceled(t *testing.T) {
	ctx := t.Context()
	_, _, d, f, key := reviewFixture(t)
	defer d.Close()
	answer := error(workspace.ErrUnreadable)
	reviews, err := f.Reviews(key, reviewBudget{}, func(ctx context.Context, in relation.Intent) (relation.Preview, []string, error) {
		if answer != nil {
			return relation.Preview{}, nil, answer
		}
		return smallEdit(ctx, in)
	})
	testutil.FailErr(t, "reviews", err)
	var waiting []relation.Intent
	for i := range 128 {
		waiting = append(waiting, renameIntent(t, key, fmt.Sprint("waits-", i), "Y"))
	}
	if left := reviews.Enqueue(ctx, waiting); len(left) != len(waiting) {
		t.Fatalf("%d of %d wait", len(left), len(waiting))
	}
	next := renameIntent(t, key, "next", "Y")
	if err := reviews.Admit(ctx, []relation.Intent{next}); !errors.Is(err, workspace.ErrReviewsFull) {
		t.Fatalf("admitted beside a full list: %v", err)
	}
	items, err := reviews.List(ctx)
	testutil.FailErr(t, "list", err)
	item := items[0]
	if !item.State.Offers(workspace.ActionCancel) || item.State.Offers(workspace.ActionApply) {
		t.Fatalf("%q offers %v", item.State, item.State.Actions())
	}
	if _, err := reviews.Decide(ctx, item.Intent.PlanID, item.Digest, true, nil); !errors.Is(err, workspace.ErrStale) {
		t.Fatalf("applied without a proposal: %v", err)
	}
	canceled, err := reviews.Decide(ctx, item.Intent.PlanID, item.Digest, false, nil)
	if err != nil || canceled.State != workspace.ReviewCanceled {
		t.Fatalf("cancel: %q, %v", canceled.State, err)
	}
	answer = nil
	if left := reviews.Enqueue(ctx, []relation.Intent{item.Intent}); len(left) != 0 {
		t.Fatal(left)
	}
	if got := proposalStates(t, reviews)[item.Intent.PlanID]; got != workspace.ReviewCanceled {
		t.Fatalf("the canceled request became %q", got)
	}
	testutil.FailErr(t, "room after the cancel", reviews.Admit(ctx, []relation.Intent{next}))
}
