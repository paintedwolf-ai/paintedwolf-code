package bootrecovery

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func self(id string) string { return id }

func itemIDs(err error) ([]string, error) {
	items, fault := SplitItems(err)
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids, fault
}

func TestOneFailedItemNeverStopsTheOthers(t *testing.T) {
	broken := errors.New("folder is a file")
	var settled []string
	err := Each(t.Context(), "session", []string{"a", "b", "c", "d"}, self, func(_ context.Context, id string) error {
		if id == "a" || id == "c" {
			return broken
		}
		settled = append(settled, id)
		return nil
	})
	if !slices.Equal(settled, []string{"b", "d"}) {
		t.Fatalf("settled = %v, want the items beside the failed ones", settled)
	}
	failed, fault := itemIDs(err)
	if fault != nil || !slices.Equal(failed, []string{"a", "c"}) || !errors.Is(err, broken) {
		t.Fatalf("failed = %v, fault = %v, err = %v", failed, fault, err)
	}
}

func TestAnEndedContextIsAFaultOfTheStep(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var visited []string
	err := Each(ctx, "session", []string{"a", "b", "c"}, self, func(ctx context.Context, id string) error {
		visited = append(visited, id)
		if id == "a" {
			return errors.New("unusable")
		}
		cancel()
		return ctx.Err()
	})
	failed, fault := itemIDs(err)
	if !slices.Equal(visited, []string{"a", "b"}) || !slices.Equal(failed, []string{"a"}) || !errors.Is(fault, context.Canceled) {
		t.Fatalf("visited = %v, failed = %v, fault = %v", visited, failed, fault)
	}
}

// Failed items stay on the stored list. A first page full of them must neither
// hide the items after it nor be tried again in the same pass.
func TestDrainReachesItemsBehindAFullPageOfFailedOnes(t *testing.T) {
	for name, unreadable := range map[string]bool{"unsettled": false, "unreadable": true} {
		t.Run(name, func(t *testing.T) {
			pending := []string{"bad-1", "bad-2", "bad-3", "good-1", "good-2", "bad-4", "good-3"}
			tries := map[string]int{}
			bad := func(id string) bool { return id[:3] == "bad" }
			list := func(_ context.Context, limit int) ([]string, error) {
				var page []string
				items := Items{Kind: "row"}
				for _, id := range pending[:min(limit, len(pending))] {
					if unreadable && bad(id) {
						items.Fail(id, errors.New("undecodable"))
						continue
					}
					page = append(page, id)
				}
				return page, items.Err()
			}
			err := Drain(t.Context(), "row", 2, list, self, func(_ context.Context, id string) error {
				tries[id]++
				if bad(id) {
					return errors.New("unusable")
				}
				pending = slices.DeleteFunc(pending, func(p string) bool { return p == id })
				return nil
			})
			failed, fault := itemIDs(err)
			testutil.FailErr(t, "drain", fault)
			slices.Sort(failed)
			want := []string{"bad-1", "bad-2", "bad-3", "bad-4"}
			if !slices.Equal(failed, want) || !slices.Equal(pending, want) {
				t.Fatalf("failed = %v, still pending = %v, want %v", failed, pending, want)
			}
			for id, n := range tries {
				if n != 1 {
					t.Fatalf("%s was tried %d times in one pass", id, n)
				}
			}
		})
	}
}

func TestFailedItemsLeaveServingAndDependentsOpen(t *testing.T) {
	broken := &ItemError{Kind: "session", ID: "a", Err: errors.New("migration is pending")}
	fault := errors.New("list sessions")
	for name, tc := range map[string]struct {
		err    error
		blocks bool
	}{
		"items":             {err: errors.Join(broken, broken)},
		"items and fault":   {err: errors.Join(broken, fault), blocks: true},
		"wrapped by step":   {err: fmt.Errorf("step: %w", broken), blocks: true},
		"fault of the step": {err: fault, blocks: true},
	} {
		t.Run(name, func(t *testing.T) {
			r, ran := New(), false
			testutil.FailErr(t, "register", r.Register(journal("folders", nil, func(context.Context) error { return tc.err })))
			testutil.FailErr(t, "register dependent", r.Register(journal("leases", []string{"folders"}, func(context.Context) error {
				ran = true
				return nil
			})))
			report, err := r.Run(t.Context(), PhaseBuild)
			testutil.FailErr(t, "run", err)
			if (report.Err() != nil) != tc.blocks || ran == tc.blocks {
				t.Fatalf("report = %v, dependent ran = %t, want blocked = %t", report.Err(), ran, tc.blocks)
			}
			if name == "items" && len(report.Outcomes[0].Unsettled) != 2 {
				t.Fatalf("the outcome lost the failed items: %+v", report.Outcomes[0])
			}
		})
	}
}
