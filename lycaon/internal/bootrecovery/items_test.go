package bootrecovery

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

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
	err := Each(t.Context(), "session", []string{"a", "b", "c", "d"}, Self, func(_ context.Context, id string) error {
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
	err := Each(ctx, "session", []string{"a", "b", "c"}, Self, func(ctx context.Context, id string) error {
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

// Failed items stay listed. A page full of them must not hide the items after it.
func TestEveryPageIsReachedPastFailedItems(t *testing.T) {
	open := []string{"a", "b", "c", "d", "e"}
	unread := errors.New("list items")
	for name, tc := range map[string]struct {
		readable int
		settled  []string
		fault    error
	}{
		"all pages":            {readable: len(open), settled: []string{"c", "d", "e"}},
		"a page is unreadable": {readable: 2, fault: unread},
	} {
		t.Run(name, func(t *testing.T) {
			var settled []string
			err := EachPage(t.Context(), "session", func(_ context.Context, after string) ([]string, error) {
				start := 0
				for start < len(open) && open[start] <= after {
					start++
				}
				if start >= tc.readable && start < len(open) {
					return nil, unread
				}
				return open[start:min(start+2, len(open))], nil
			}, Self, func(_ context.Context, id string) error {
				if id < "c" {
					return errors.New("unusable")
				}
				settled = append(settled, id)
				return nil
			})
			failed, fault := itemIDs(err)
			if !slices.Equal(settled, tc.settled) || !slices.Equal(failed, []string{"a", "b"}) || !errors.Is(fault, tc.fault) {
				t.Fatalf("settled = %v, failed = %v, fault = %v", settled, failed, fault)
			}
		})
	}
}

// A stored row that cannot be read is reported like an item that cannot be
// settled, on whichever page it stands.
func TestAnUnreadableItemNeverStopsTheOthers(t *testing.T) {
	broken := errors.New("unreadable")
	read := func(rows ...string) ([]string, error) {
		return Read("chat", rows, Self, func(row string) (string, error) {
			if row == "a" || row == "d" || row == "e" {
				return "", broken
			}
			return row, nil
		})
	}
	stored := []string{"a", "b", "c", "d", "e", "f"}
	for name, pass := range map[string]func(settle func(context.Context, string) error) error{
		"listed at once": func(settle func(context.Context, string) error) error {
			return EachListed(t.Context(), "chat", func(context.Context) ([]string, error) { return read(stored...) }, Self, settle)
		},
		"listed in pages": func(settle func(context.Context, string) error) error {
			return EachPage(t.Context(), "chat", func(_ context.Context, after string) ([]string, error) {
				rest := slices.DeleteFunc(slices.Clone(stored), func(id string) bool { return id <= after })
				return read(rest[:min(2, len(rest))]...)
			}, Self, settle)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var settled []string
			failed, fault := itemIDs(pass(func(_ context.Context, id string) error {
				settled = append(settled, id)
				if id == "c" {
					return broken
				}
				return nil
			}))
			slices.Sort(failed)
			if fault != nil || !slices.Equal(settled, []string{"b", "c", "f"}) || !slices.Equal(failed, []string{"a", "c", "d", "e"}) {
				t.Fatalf("settled = %v, failed = %v, fault = %v", settled, failed, fault)
			}
		})
	}
}
