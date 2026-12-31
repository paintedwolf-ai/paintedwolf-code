package recordcommits_test

import (
	"context"
	"errors"
	"fmt"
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
			p, err := call.Propose(t.Context(), "op", slices.Concat(finding("said"), atEnd("later")), recordcommits.Admission{})
			testutil.FailErr(t, "propose", err)
			_, err = call.Commit(t.Context(), p)
			testutil.FailErr(t, "commit", err)
			return call
		}, []string{"said"}},
		{"commit part behind an unread root", func(t *testing.T, b *recordcommitstest.Bench) *recordcommits.Call {
			call := b.Store.Begin("s", "call", "worker")
			p, err := call.Propose(t.Context(), "op", finding("start"), recordcommits.Admission{})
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
	p, err := call.Propose(t.Context(), "op", atEnd("owed"), recordcommits.Admission{})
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

// A service sees what the session's earlier commits still owe it, and nothing
// that they applied, that a stop refused, or that another session or a later
// commit owes.
func TestValidateSeesWhatEarlierCommitsOwe(t *testing.T) {
	b := recordcommitstest.New(t, "s", "other")
	var told []string
	b.Owed = func(service string, owed recordcommits.Owed) {
		told = nil
		for _, r := range owed.Requests {
			if r.Service != service || owed.Unreadable {
				t.Errorf("%s was told %+v", service, owed)
			}
			told = append(told, r.Values["name"].(string))
		}
	}
	commit := func(c *recordcommits.Call, op string, requests []recordrelations.WriteRequest) {
		t.Helper()
		p, err := c.Propose(t.Context(), op, requests, recordcommits.Admission{})
		testutil.FailErr(t, "propose "+op, err)
		_, err = c.Commit(t.Context(), p)
		testutil.FailErr(t, "commit "+op, err)
	}
	sees := func(when string, want ...string) {
		t.Helper()
		if !slices.Equal(told, want) {
			t.Fatalf("%s: told %v, want %v", when, told, want)
		}
	}
	call, other := b.Store.Begin("s", "call", "worker"), b.Store.Begin("other", "call", "worker")
	commit(other, "elsewhere", atEnd("elsewhere"))
	commit(call, "one", slices.Concat(finding("applied"), atEnd("first")))
	sees("first commit")
	commit(call, "two", atEnd("second"))
	sees("second commit", "first")
	commit(call, "three", finding("unrelated"))
	sees("another service")

	_, err := call.End(t.Context())
	testutil.FailErr(t, "end", err)
	next := b.Store.Begin("s", "next", "worker")
	commit(next, "four", atEnd("third"))
	sees("after the call settled")
	testutil.FailErr(t, "stop", b.Store.Stop(t.Context(), []string{"s"}))
	commit(b.Store.Begin("s", "last", "worker"), "five", atEnd("fourth"))
	sees("after a stop")
}

// A record that was set aside for good is not owed to a later commit. One whose
// requests cannot be read still is, and the service is told only that.
func TestWhatIsSetAsideIsNotOwedAsARequest(t *testing.T) {
	for name, c := range map[string]struct {
		verdict    recordcommits.RootVerdict
		apply      error
		aside      recordcommits.SetAside
		unreadable bool
	}{
		"root replaced":       {verdict: recordcommits.RootReplaced, aside: recordcommits.RootWasReplaced},
		"prepared unreadable": {verdict: recordcommits.RootCommitted, apply: recordcommits.ErrPreparedUnreadable, aside: recordcommits.RequestsUnreadable, unreadable: true},
	} {
		t.Run(name, func(t *testing.T) {
			b := recordcommitstest.New(t, "s")
			b.Roots = scriptedRoot(func(context.Context) (recordcommits.RootVerdict, error) { return c.verdict, nil })
			b.Open()
			_, pending := prepare(t, b, "s", "earlier")
			pending.Release()
			b.Refuse = func(string, []recordrelations.WriteRequest) error { return c.apply }
			testutil.FailErr(t, "recover", b.NewStore().Recover(t.Context(), "s"))
			if want := []string{"prepared:" + string(c.aside)}; !slices.Equal(b.Unsettled(), want) {
				t.Fatalf("unsettled %v, want %v", b.Unsettled(), want)
			}
			b.Refuse = nil
			var owed recordcommits.Owed
			b.Owed = func(_ string, o recordcommits.Owed) { owed = o }
			call := b.Store.Begin("s", "next", "worker")
			_, err := call.Commit(t.Context(), propose(t, call, "later"))
			testutil.FailErr(t, "commit after it", err)
			if len(owed.Requests) != 0 || owed.Unreadable != c.unreadable {
				t.Fatalf("the later commit was told %+v", owed)
			}
		})
	}
}

// Every user of one call counts the commits of an operation together.
func TestUsersOfOneCallShareItsPositions(t *testing.T) {
	b := recordcommitstest.New(t, "s")
	first, second := b.Store.Begin("s", "call", "worker"), b.Store.Begin("s", "call", "worker")
	for i, call := range []*recordcommits.Call{first, second, first} {
		p, err := call.Propose(t.Context(), "op", finding(fmt.Sprintf("row %d", i)), recordcommits.Admission{})
		testutil.FailErr(t, "propose", err)
		_, err = call.Commit(t.Context(), p)
		testutil.FailErr(t, "commit", err)
	}
	if got := b.Records("op"); got != 3 {
		t.Fatalf("%d records, want 3", got)
	}
}
