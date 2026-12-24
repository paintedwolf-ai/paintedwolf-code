package recordcommits_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

func atEnd(name string) []recordrelations.WriteRequest {
	return []recordrelations.WriteRequest{{
		Relation: recordrelations.HostResources, Service: recordcommitstest.Resources, Op: recordrelations.RequestInsert,
		Columns: []string{"name"}, Values: map[string]any{"id": name, "name": name}, ID: name, Settles: recordrelations.SettleInvocationEnd,
	}}
}

// After a stop nothing that a call still owed starts, whether the call ends, the
// host restarts, or a root that could not be read comes back.
func TestStoppedSessionStartsNothing(t *testing.T) {
	for _, left := range []struct {
		name string
		// owe leaves work undecided and returns the call that owes it.
		owe func(t *testing.T, b *recordcommitstest.Bench) *recordcommits.Call
		// kept is what had settled before the stop.
		kept []string
	}{
		{"end part", func(t *testing.T, b *recordcommitstest.Bench) *recordcommits.Call {
			call := b.Store.Begin("s", "call", "worker")
			p, err := call.Propose(t.Context(), "op", slices.Concat(finding("said"), atEnd("later")), nil)
			testutil.FailErr(t, "propose", err)
			_, err = call.Commit(t.Context(), p)
			testutil.FailErr(t, "commit", err)
			return call
		}, []string{"said"}},
		{"commit part behind an unread root", func(t *testing.T, b *recordcommitstest.Bench) *recordcommits.Call {
			call := b.Store.Begin("s", "call", "worker")
			p, err := call.Propose(t.Context(), "op", finding("start"), nil)
			testutil.FailErr(t, "propose", err)
			pending, err := call.Prepare(t.Context(), p, "root", 1)
			testutil.FailErr(t, "prepare", err)
			pending.Release()
			return call
		}, nil},
	} {
		for _, restart := range []bool{false, true} {
			name := left.name + "/call ends"
			if restart {
				name = left.name + "/restart"
			}
			t.Run(name, func(t *testing.T) {
				b := recordcommitstest.New(t, "s", "other")
				b.Roots = scriptedRoot(committedRoot)
				seen := map[string]*observed{}
				b.Serve = func(name string, base recordcommits.Service) recordcommits.Service {
					seen[name] = &observed{t: t, Service: base}
					return seen[name]
				}
				b.Open()
				call := left.owe(t, b)
				testutil.FailErr(t, "stop", b.Store.Stop(t.Context(), []string{"s"}))
				if restart {
					b.Open()
				} else {
					_, err := call.End(t.Context())
					testutil.FailErr(t, "end", err)
				}
				testutil.FailErr(t, "recover", b.Store.RecoverAll(t.Context()))
				got := slices.Concat(b.Effects(recordcommitstest.Findings, ""), b.Effects(recordcommitstest.Resources, ""))
				if !slices.Equal(got, left.kept) || len(b.Unsettled()) != 0 {
					t.Fatalf("applied %v, unsettled %v", got, b.Unsettled())
				}
			})
		}
	}
}

// The stopped call commits nothing more and its end part keeps the stop as its
// refusal. A later call of the session and another session work as before.
func TestStopEndsOnlyWhatRan(t *testing.T) {
	b := recordcommitstest.New(t, "s", "other")
	call := b.Store.Begin("s", "call", "worker")
	p, err := call.Propose(t.Context(), "op", atEnd("owed"), nil)
	testutil.FailErr(t, "propose", err)
	_, err = call.Commit(t.Context(), p)
	testutil.FailErr(t, "commit", err)
	late := propose(t, call, "late")
	beside := b.Store.Begin("other", "call", "worker")
	testutil.FailErr(t, "stop", b.Store.Stop(t.Context(), []string{"s"}))
	if _, err := call.Commit(t.Context(), late); !errors.Is(err, recordcommits.ErrStopped) || b.Records("late") != 0 {
		t.Fatalf("a stopped call committed: %v", err)
	}
	ended, err := call.End(t.Context())
	testutil.FailErr(t, "end", err)
	var refused *recordrelations.RequestInvalidError
	if len(ended) != 1 || !errors.As(ended[0].Err(), &refused) || refused.Reason != recordcommits.ReasonStopped {
		t.Fatalf("end part became %+v", ended)
	}
	next := b.Store.Begin("s", "next", "worker")
	for operation, c := range map[string]*recordcommits.Call{"beside": beside, "next": next} {
		_, err := c.Commit(t.Context(), propose(t, c, operation))
		testutil.FailErr(t, operation, err)
	}
}
