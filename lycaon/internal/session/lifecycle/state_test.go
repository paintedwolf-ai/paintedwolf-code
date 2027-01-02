package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCancellationSourcePreservesAttributionAndJoinedFailures(t *testing.T) {
	user := Interruption{Source: api.TurnCancellationSourceUser, Cause: context.Canceled}
	shutdown := Interruption{Source: api.TurnCancellationSourceShutdown, Cause: context.Canceled}
	wrapped := fmt.Errorf("admission stopped: %w", shutdown)
	for _, tc := range []struct {
		name         string
		err          error
		want         api.TurnCancellationSource
		wantHostCont bool
	}{
		{name: "wrapped typed stop", err: wrapped, want: api.TurnCancellationSourceShutdown},
		{name: "user wins among interruptions", err: errors.Join(wrapped, user), want: api.TurnCancellationSourceUser},
		{name: "wrapped join preserves independent failure", err: fmt.Errorf("turn ended: %w", errors.Join(user, errors.New("journal failed")))},
		{name: "sole host continuation", err: ErrHostContinuation, want: api.TurnCancellationSourceHost, wantHostCont: true},
		{name: "host continuation joined with shutdown", err: errors.Join(ErrHostContinuation, shutdown), want: api.TurnCancellationSourceShutdown},
		{name: "shutdown joined with host continuation", err: errors.Join(shutdown, ErrHostContinuation), want: api.TurnCancellationSourceShutdown},
		{name: "host continuation joined with user", err: errors.Join(ErrHostContinuation, user), want: api.TurnCancellationSourceUser},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := CancellationSource(tc.err); got != tc.want {
				t.Fatalf("cancellation source = %q, want %q", got, tc.want)
			}
			if got := IsHostContinuation(tc.err); got != tc.wantHostCont {
				t.Fatalf("IsHostContinuation = %v, want %v", got, tc.wantHostCont)
			}
		})
	}
}

func TestStopAdmissionIsLinearizedPerSessionTree(t *testing.T) {
	mgr := New(nil)
	first, second := "first", "second"
	mgr.Know(first, first)

	admitted := make(chan struct{})
	release := make(chan struct{})
	admissionDone := make(chan error, 1)
	go func() {
		admissionDone <- mgr.WithSessionTreeAdmission(t.Context(), first, func() error {
			close(admitted)
			<-release
			return nil
		})
	}()
	<-admitted

	otherFlight, leader := mgr.Begin(second)
	if !leader {
		t.Fatal("independent session stop was not admitted")
	}
	mgr.Finish(second, otherFlight, nil)

	firstStarted := make(chan struct{})
	firstResult := make(chan *Flight, 1)
	go func() {
		close(firstStarted)
		flight, _ := mgr.Begin(first)
		firstResult <- flight
	}()
	<-firstStarted
	testutil.WaitFor(t, "the second stop holds the session gate", func() bool {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		gate := mgr.gates[first]
		return gate != nil && gate.refs >= 2
	})
	select {
	case <-firstResult:
		t.Fatal("stop crossed an in-flight admission for the same session tree")
	default:
	}
	close(release)
	testutil.FailErr(t, "finish admission", <-admissionDone)
	flight := <-firstResult
	mgr.Finish(first, flight, nil)
}

type treeSessions map[string]*api.Session

func (s treeSessions) Get(_ context.Context, id string) (*api.Session, error) {
	if sess := s[id]; sess != nil {
		return sess, nil
	}
	return nil, errors.New("session missing")
}

func TestChildAdmissionAndTurnTokensShareTheirRootStop(t *testing.T) {
	gate := New(treeSessions{
		"root": {ID: "root"}, "child": {ID: "child", ParentSessionID: "root", RootSessionID: "root"},
		"grandchild": {ID: "grandchild", ParentSessionID: "child", RootSessionID: "root"}, "other": {ID: "other"},
	})
	token, err := gate.Capture(t.Context(), "grandchild")
	testutil.FailErr(t, "capture child turn", err)
	flight, leader := gate.Begin("root")
	stopping, err := gate.InProgress(t.Context(), "grandchild")
	testutil.FailErr(t, "ask for the stop", err)
	if !leader || !stopping || gate.MayDrain(token) {
		t.Fatal("root stop did not invalidate its child turn")
	}
	if err := gate.WithSessionTreeAdmission(t.Context(), "child", func() error { t.Fatal("child admitted during root stop"); return nil }); !errors.Is(err, ErrStopping) {
		t.Fatalf("child admission = %v", err)
	}
	if _, err := gate.Capture(t.Context(), "grandchild"); !errors.Is(err, ErrStopping) {
		t.Fatalf("child turn = %v", err)
	}
	testutil.FailErr(t, "admit independent tree", gate.WithSessionTreeAdmission(t.Context(), "other", func() error { return nil }))
	gate.Finish("root", flight, nil)
	if gate.MayDrain(token) {
		t.Fatal("pre-stop child token became valid again")
	}
	next, err := gate.Capture(t.Context(), "child")
	testutil.FailErr(t, "capture next child turn", err)
	if !gate.MayDrain(next) {
		t.Fatal("post-stop child turn remained blocked")
	}
}
