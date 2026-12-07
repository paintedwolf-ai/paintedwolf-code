package workeroutcomes_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubClosure struct {
	baselines map[string]guard.ProgressClosureBaseline
}

func (s *stubClosure) Baseline(rootID string) (guard.ProgressClosureBaseline, bool) {
	b, ok := s.baselines[rootID]
	return b, ok
}

type stubDecisions struct {
	byJob map[string]api.WorkerDecisionRequest
}

func (s *stubDecisions) GetByJob(_ context.Context, jobID string) (api.WorkerDecisionRequest, bool, error) {
	req, ok := s.byJob[jobID]
	return req, ok, nil
}

// EnvelopeForTerminal carries job identity, completion time, and digest ref,
// without freezing worker_result at completion time.
func TestTerminalEnvelopeCarriesIdentityNotFrozenResultNotice(t *testing.T) {
	digests := workeroutcomes.NewDigests()
	digests.Put("job-1", "digest-body")
	results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Digests: digests})
	called := false
	results.SetResultNotices(func(_ context.Context, jobID string) (map[string]any, bool, error) {
		called = true
		return map[string]any{"worker": "fixer", "result_handle": "result-1"}, true, nil
	})
	env := results.EnvelopeForTerminal(t.Context(), "coord", "job-1")
	if called {
		t.Fatal("EnvelopeForTerminal must not freeze worker_result at completion time")
	}
	if env.Subject != "job-1" {
		t.Fatalf("Subject = %q, want %q", env.Subject, "job-1")
	}
	if env.CompletedAt == nil || env.CompletedAt.IsZero() {
		t.Fatal("CompletedAt must be set")
	}
	if env.WorkerDigest != "digest-body" {
		t.Fatalf("WorkerDigest = %q, want %q", env.WorkerDigest, "digest-body")
	}
	if _, frozen := env.Vars["worker_result"]; frozen {
		t.Fatalf("worker_result must not be stored in terminal envelope: %#v", env.Vars)
	}
}

// CompletedResult reads live result notices on every call and reconciles
// acknowledgement against the progress closure latch.
func TestCompletedResultReadsLiveState(t *testing.T) {
	closure := &stubClosure{baselines: map[string]guard.ProgressClosureBaseline{
		"coord": {JobIDs: []string{"job-1"}},
	}}
	notice := map[string]any{
		"worker": "fixer", "result_handle": "result-1",
		"disposition": "landed", "acknowledged": true,
	}
	for name, tc := range map[string]struct {
		ok      bool
		err     error
		wantAck bool
		wantOK  bool
	}{
		"closure armed overrides ack": {ok: true, wantAck: false, wantOK: true},
		"no round":                    {ok: false, wantOK: false},
		"load failure":                {err: errors.New("store closed"), wantOK: false},
	} {
		t.Run(name, func(t *testing.T) {
			results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Closure: closure})
			results.SetResultNotices(func(_ context.Context, _ string) (map[string]any, bool, error) {
				return notice, tc.ok, tc.err
			})
			got, ok, err := results.CompletedResult(t.Context(), "coord", "job-1")
			if tc.err != nil {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if got["acknowledged"] != tc.wantAck {
				t.Fatalf("acknowledged = %v, want %v", got["acknowledged"], tc.wantAck)
			}
			if !reflect.DeepEqual(got["disposition"], "landed") {
				t.Fatalf("disposition = %v, want landed", got["disposition"])
			}
		})
	}
}

// CompletionOwed evaluates the exact truth table over disposition x acknowledged x decision_pending
// and reflects state mutations immediately on subsequent calls.
func TestCompletionOwedTruthTableAndLiveMutation(t *testing.T) {
	dispositions := []string{"pending", "landed", "rejected", "shelved", "none"}
	for _, disp := range dispositions {
		for _, ack := range []bool{false, true} {
			for _, dec := range []bool{false, true} {
				decisions := &stubDecisions{byJob: map[string]api.WorkerDecisionRequest{}}
				if dec {
					decisions.byJob["job-1"] = api.WorkerDecisionRequest{Question: "Proceed?"}
				}
				results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Decisions: decisions})
				results.SetResultNotices(func(_ context.Context, _ string) (map[string]any, bool, error) {
					return map[string]any{
						"disposition":  disp,
						"acknowledged": ack,
					}, true, nil
				})
				owed, facts := results.CompletionOwed(t.Context(), "coord", "job-1")
				wantOwed := !(ack && disp != "pending" && !dec)
				if owed != wantOwed {
					t.Fatalf("disp=%s ack=%v dec=%v: owed=%v want %v (facts=%+v)", disp, ack, dec, owed, wantOwed, facts)
				}
				if facts.Disposition != disp || facts.Acknowledged != ack || facts.DecisionPending != dec {
					t.Fatalf("facts = %+v, want {Disposition:%s Acknowledged:%v DecisionPending:%v}", facts, disp, ack, dec)
				}
			}
		}
	}

	// Verify live mutation: pending+unack -> landed+unack (still owed) -> landed+ack (not owed).
	liveDisp := "pending"
	liveAck := false
	results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{})
	results.SetResultNotices(func(_ context.Context, _ string) (map[string]any, bool, error) {
		return map[string]any{"disposition": liveDisp, "acknowledged": liveAck}, true, nil
	})
	if owed, _ := results.CompletionOwed(t.Context(), "coord", "job-1"); !owed {
		t.Fatal("pending+unack must be owed")
	}
	liveDisp = "landed"
	if owed, _ := results.CompletionOwed(t.Context(), "coord", "job-1"); !owed {
		t.Fatal("landed+unack must still be owed")
	}
	liveAck = true
	if owed, _ := results.CompletionOwed(t.Context(), "coord", "job-1"); owed {
		t.Fatal("landed+ack with no decision must not be owed")
	}
}
