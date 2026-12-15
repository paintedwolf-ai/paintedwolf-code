package sourceparse

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
)

type retainedAccount struct {
	root            string
	available, held int64
	releaseCount    int
	onReserve       func()
}

func (b *retainedAccount) Reserve(_ context.Context, root string, n int64) (func(), error) {
	if root != b.root || n <= 0 || n > b.available-b.held {
		return nil, graph.ErrLimit
	}
	b.held += n
	if b.onReserve != nil {
		b.onReserve()
	}
	return func() { b.held -= n; b.releaseCount++ }, nil
}

func TestDetachedCallsPreserveExactSitesAcrossLifetimes(t *testing.T) {
	for _, tc := range []struct{ path, source string }{
		{"p.py", "def helper(): return 0\ndef f():\n    helper()\n    return helper()\n"},
		{"p.go", "package p\nfunc helper() int{return 0}\nfunc f()int{helper();return helper()}\n"},
		{"p.js", "function helper(){return 0}\nfunction f(){helper(); return helper()}\n"},
	} {
		for _, partial := range []bool{false, true} {
			t.Run(tc.path, func(t *testing.T) {
				v := &pinnedCapture{workspace: workspace{tc.path: tc.source}, partial: partial}
				id := v.Identity()
				target := targetFromCapture(t, v.workspace, tc.path, "helper")
				c, p := graph.NewCacheWithBudget(nil), New()
				s := graph.NewSourceWithBudget(c, v, p, nil)
				defer c.Close()
				defer s.Close()
				ctx := t.Context()
				budget := &retainedAccount{root: id.RootID}
				if _, err := s.DetachCalls(ctx, id, budget); !errors.Is(err, graph.ErrRevoked) {
					t.Fatal("unprepared evidence accepted")
				}
				testutil.FailErr(t, "prepare", s.PrepareCalls(ctx))
				cold, err := s.LookupCalls(ctx, id, target, 2)
				testutil.FailErr(t, "cold", err)
				if len(cold.Resolved) != 2 || cold.Complete && partial {
					t.Fatalf("missing or overclaimed sites: %+v", cold)
				}
				for i, want := range []int{strings.Index(tc.source, "helper();"), strings.LastIndex(tc.source, "helper()")} {
					if want < 0 {
						want = strings.Index(tc.source, "helper()\n")
					}
					site := cold.Resolved[i]
					if site.Path != tc.path || site.StartByte != want || site.EndByte != want+len("helper()") {
						t.Fatalf("wrong byte range %+v want %d", site, want)
					}
				}
				if _, err := s.DetachCalls(ctx, id, budget); !errors.Is(err, graph.ErrLimit) || budget.held != 0 {
					t.Fatal("retention denial did not roll back")
				}
				budget.available = 1 << 20
				warm, err := s.DetachCalls(ctx, id, budget)
				testutil.FailErr(t, "detach", err)
				defer warm.Close()
				if warm.RetainedBytes() <= 0 || warm.RetainedBytes() != budget.held {
					t.Fatal("unaccounted copy")
				}
				testutil.FailErr(t, "close source", s.Close())
				testutil.FailErr(t, "close syntax", c.Close())
				v.revokeAt = 1
				checks, reads, lists, parses := v.checks, v.reads, v.lists, p.ParseCount()
				live := func(_ context.Context, scope graph.Identity) error {
					if scope != id {
						return graph.ErrRevoked
					}
					return nil
				}
				for range 3 {
					got, err := warm.LookupCalls(ctx, id, target, 2, live)
					testutil.FailErr(t, "warm", err)
					if !reflect.DeepEqual(got, cold) {
						t.Fatalf("changed answer %+v want %+v", got, cold)
					}
					got.Resolved[0].Path = "mutated"
					one, err := warm.LookupCalls(ctx, id, target, 1, live)
					if err != nil || !one.Truncated || one.Complete || len(one.Resolved) != 1 || one.Resolved[0] != cold.Resolved[0] {
						t.Fatalf("bad prefix %+v %v", one, err)
					}
				}
				if v.checks != checks || v.reads != reads || v.lists != lists || p.ParseCount() != parses || c.Stats().Bytes != 0 {
					t.Fatal("warm evidence retained or contacted its origin")
				}
				for _, change := range []string{"authority", "snapshot", "root", "before", "after", "delivery", "closed"} {
					active := id
					switch change {
					case "authority":
						active.Visibility += "x"
					case "snapshot":
						active.SnapshotID += "x"
					case "root":
						active.RootID += "x"
					}
					calls := 0
					valid := func(context.Context, graph.Identity) error {
						calls++
						if change == "before" || change == "after" && calls == 2 || change == "delivery" && calls == 3 {
							return graph.ErrRevoked
						}
						if change == "closed" && calls == 2 {
							return warm.Close()
						}
						return nil
					}
					got, err := warm.LookupCalls(ctx, active, target, 2, valid)
					if change == "delivery" {
						if err != nil || !errors.Is(warm.ValidateCalls(ctx, id, valid), graph.ErrRevoked) {
							t.Fatal("stale delivery accepted")
						}
					} else if !errors.Is(err, graph.ErrRevoked) || got.TargetID != "" || len(got.Resolved) != 0 {
						t.Fatalf("exposure on %s: %+v %v", change, got, err)
					}
				}
				testutil.FailErr(t, "repeat close", warm.Close())
				if _, err := warm.LookupCalls(ctx, id, target, 2, live); !errors.Is(err, graph.ErrRevoked) || budget.held != 0 || budget.releaseCount != 1 || warm.RetainedBytes() != 0 {
					t.Fatal("released selection remained usable")
				}
			})
		}
	}
}

func TestDetachedCallsRollBackFaultsAfterAdmission(t *testing.T) {
	for _, fault := range []string{"cancellation", "authority"} {
		t.Run(fault, func(t *testing.T) {
			c := graph.NewCacheWithBudget(nil)
			defer c.Close()
			v := &pinnedCapture{workspace: workspace{"p.py": "def helper(): return 0\n"}}
			s := graph.NewSourceWithBudget(c, v, New(), nil)
			defer s.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			testutil.FailErr(t, "prepare", s.PrepareCalls(ctx))
			b := &retainedAccount{available: 1 << 20, root: v.Identity().RootID, onReserve: func() {
				if fault == "authority" {
					v.revokeAt = 1
				} else {
					cancel()
				}
			}}
			if got, err := s.DetachCalls(ctx, v.Identity(), b); err == nil || got != nil || b.held != 0 || b.releaseCount != 1 {
				t.Fatalf("fault left a published copy: %v %+v", err, b)
			}
		})
	}
}
