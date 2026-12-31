package workeroutcomes_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type standaloneSessions struct{ workeroutcomes.Sessions }

func (standaloneSessions) Get(ctx context.Context, id string) (*api.Session, error) {
	return testutil.StandaloneChats{}.Get(ctx, id)
}

type stubClosure struct {
	baselines map[string]guard.ProgressClosureBaseline
}

func (s *stubClosure) Baseline(rootID string) (guard.ProgressClosureBaseline, bool) {
	b, ok := s.baselines[rootID]
	return b, ok
}

type stubDecisions struct {
	byJob map[string]api.WorkerDecisionRequest
	err   error
}

func (s *stubDecisions) GetByJob(_ context.Context, jobID string) (api.WorkerDecisionRequest, bool, error) {
	if s.err != nil {
		return api.WorkerDecisionRequest{}, false, s.err
	}
	req, ok := s.byJob[jobID]
	return req, ok, nil
}

// EnvelopeForTerminal carries job identity, completion time, and digest ref,
// without freezing worker_result at completion time.
func TestTerminalEnvelopeCarriesIdentityNotFrozenResultNotice(t *testing.T) {
	digests := workeroutcomes.NewDigests()
	digests.Put("job-1", "digest-body")
	finished := time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC)
	results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Digests: digests, Tasks: &fakeCycleLedger{tasks: map[string]*api.WorkerTask{"job-1": {ID: "job-1", CompletedAt: &finished}}}})
	called := false
	results.SetResultNotices(func(_ context.Context, jobID string) (*anchor.FinishedWorker, int, error) {
		called = true
		return &anchor.FinishedWorker{Worker: "fixer", ResultHandle: "result-1"}, 1, nil
	})
	env := results.EnvelopeForTerminal(t.Context(), "coord", "job-1")
	if called {
		t.Fatal("EnvelopeForTerminal must not freeze worker_result at completion time")
	}
	if env.Subject != "job-1" {
		t.Fatalf("Subject = %q, want %q", env.Subject, "job-1")
	}
	if env.CompletedAt == nil || !env.CompletedAt.Equal(finished) {
		t.Fatalf("CompletedAt = %v, want the task's %v", env.CompletedAt, finished)
	}
	if env.WorkerDigest != "digest-body" {
		t.Fatalf("WorkerDigest = %q, want %q", env.WorkerDigest, "digest-body")
	}
	if _, frozen := env.Vars["worker_result"]; frozen {
		t.Fatalf("worker_result must not be stored in terminal envelope: %#v", env.Vars)
	}
}

// ObserveCompletion reads a single coherent live snapshot of result notice,
// progress closure, and decision state, propagating read errors.
func TestObserveCompletionSingleCoherentSnapshot(t *testing.T) {
	closure := &stubClosure{baselines: map[string]guard.ProgressClosureBaseline{
		"coord": {JobIDs: []string{"job-1"}},
	}}
	notice := &anchor.FinishedWorker{
		Worker: "fixer", ResultHandle: "result-1",
		Disposition: "landed", Acknowledged: true,
	}
	for name, tc := range map[string]struct {
		ok        bool
		noticeErr error
		decErr    error
		wantAck   bool
		wantOwed  bool
		wantOK    bool
	}{
		"closure armed overrides ack": {ok: true, wantAck: false, wantOwed: true, wantOK: true},
		"no round":                    {ok: false, wantOwed: true, wantOK: false},
		"notice load failure":         {noticeErr: errors.New("store closed")},
		"decision load failure":       {ok: true, decErr: errors.New("decision db busy")},
	} {
		t.Run(name, func(t *testing.T) {
			decisions := &stubDecisions{err: tc.decErr}
			results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Sessions: standaloneSessions{}, Closure: closure, Decisions: decisions})
			calls := 0
			results.SetResultNotices(func(_ context.Context, _ string) (*anchor.FinishedWorker, int, error) {
				calls++
				if !tc.ok {
					return nil, 0, tc.noticeErr
				}
				return notice, 1, tc.noticeErr
			})
			obs, err := results.ObserveCompletion(t.Context(), "coord", "job-1")
			if tc.noticeErr != nil || tc.decErr != nil {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if calls != 1 {
				t.Fatalf("resultNotices calls = %d, want 1", calls)
			}
			if (obs.Notice != nil) != tc.wantOK || obs.Owed != tc.wantOwed {
				t.Fatalf("obs = %+v, want notice=%v Owed=%v", obs, tc.wantOK, tc.wantOwed)
			}
			if obs.Notice == nil {
				return
			}
			if obs.Notice.Acknowledged != tc.wantAck {
				t.Fatalf("acknowledged = %v, want %v", obs.Notice.Acknowledged, tc.wantAck)
			}
			if obs.Notice.Disposition != "landed" {
				t.Fatalf("disposition = %v, want landed", obs.Notice.Disposition)
			}
		})
	}
}

// Admission and kick staging must agree across independent obligations.
func TestCompletionOwedTruthTableAndLiveMutation(t *testing.T) {
	dispositions := []string{"pending", "landed", "rejected", "shelved", "none"}
	for _, disp := range dispositions {
		for _, ack := range []bool{false, true} {
			for _, dec := range []bool{false, true} {
				for _, presented := range []bool{false, true} {
					decisions := &stubDecisions{byJob: map[string]api.WorkerDecisionRequest{}}
					if dec {
						decisions.byJob["job-1"] = api.WorkerDecisionRequest{Question: "Proceed?"}
					}
					results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Decisions: decisions, Presentation: func(context.Context, string, string) (int, bool, error) { return 1, presented, nil }})
					results.SetResultNotices(func(_ context.Context, _ string) (*anchor.FinishedWorker, int, error) {
						return &anchor.FinishedWorker{
							Disposition:  disp,
							Acknowledged: ack,
						}, 1, nil
					})
					owed, facts, err := results.CompletionOwed(t.Context(), "coord", "job-1")
					if err != nil {
						t.Fatalf("disp=%s ack=%v dec=%v: unexpected error: %v", disp, ack, dec, err)
					}
					wantOwed := dec || disp == "pending" || !(ack || presented)
					observation, err := results.ObserveCompletion(t.Context(), "coord", "job-1")
					if err != nil || observation.Facts != facts || observation.Owed != wantOwed || observation.Attempt != 1 {
						t.Fatalf("staging disagrees with admission %+v vs %+v (%v)", observation, facts, err)
					}
					if owed != wantOwed {
						t.Fatalf("disp=%s ack=%v dec=%v: owed=%v want %v (facts=%+v)", disp, ack, dec, owed, wantOwed, facts)
					}
					if facts.Presented != presented || facts.Disposition != disp || facts.Acknowledged != ack || facts.DecisionPending != dec {
						t.Fatalf("facts = %+v, want {Disposition:%s Acknowledged:%v DecisionPending:%v}", facts, disp, ack, dec)
					}
				}
			}
		}
	}

	// Verify live mutation: pending+unack -> landed+unack (still owed) -> landed+ack (not owed).
	liveDisp := "pending"
	liveAck := false
	results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{})
	results.SetResultNotices(func(_ context.Context, _ string) (*anchor.FinishedWorker, int, error) {
		return &anchor.FinishedWorker{Disposition: liveDisp, Acknowledged: liveAck}, 1, nil
	})
	if owed, _, err := results.CompletionOwed(t.Context(), "coord", "job-1"); err != nil || !owed {
		t.Fatalf("pending+unack: owed=%v err=%v, want true, nil", owed, err)
	}
	liveDisp = "landed"
	if owed, _, err := results.CompletionOwed(t.Context(), "coord", "job-1"); err != nil || !owed {
		t.Fatalf("landed+unack: owed=%v err=%v, want true, nil", owed, err)
	}
	liveAck = true
	if owed, _, err := results.CompletionOwed(t.Context(), "coord", "job-1"); err != nil || owed {
		t.Fatalf("landed+ack: owed=%v err=%v, want false, nil", owed, err)
	}
}

// CompletionOwed prefers lightweight ResultFactsLookup without building full
// notices or path lists, and preserves the obligation on decision-store read
// failure even when the job is landed and acknowledged.
func TestCompletionOwedLightweightFactsAndDecisionReadError(t *testing.T) {
	decisions := &stubDecisions{
		byJob: map[string]api.WorkerDecisionRequest{"job-1": {Question: "Approve?"}},
		err:   errors.New("sqlite busy"),
	}
	results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Decisions: decisions})
	noticeCalled := false
	results.SetResultNotices(func(_ context.Context, _ string) (*anchor.FinishedWorker, int, error) {
		noticeCalled = true
		return nil, 0, nil
	})
	factsCalls := 0
	results.SetResultFacts(func(_ context.Context, _ string) (string, bool, bool, error) {
		factsCalls++
		return "landed", true, true, nil
	})

	// Transient decision read error on a landed+acknowledged job must NOT report not-owed.
	owed, _, err := results.CompletionOwed(t.Context(), "coord", "job-1")
	if err == nil || !owed {
		t.Fatalf("on decision read failure: owed=%v err=%v, want owed=true err!=nil", owed, err)
	}
	if noticeCalled {
		t.Fatal("CompletionOwed built full result notice despite lightweight ResultFactsLookup")
	}
	if factsCalls != 1 {
		t.Fatalf("factsCalls = %d, want 1", factsCalls)
	}

	// Recovery with open decision returns owed=true, DecisionPending=true, err=nil.
	decisions.err = nil
	owed, facts, err := results.CompletionOwed(t.Context(), "coord", "job-1")
	if err != nil || !owed || !facts.DecisionPending {
		t.Fatalf("after recovery: owed=%v facts=%+v err=%v, want owed=true DecisionPending=true err=nil", owed, facts, err)
	}
	if noticeCalled {
		t.Fatal("CompletionOwed must not build full result notice when ResultFactsLookup is configured")
	}
}

type stubJobReader struct {
	tasks     map[string]*api.WorkerTask
	err       error
	readCalls int
}

func (s *stubJobReader) Get(id string) (*api.WorkerTask, bool) {
	if s.err != nil {
		return nil, false
	}
	t, ok := s.tasks[id]
	return t, ok
}

func (s *stubJobReader) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	s.readCalls++
	if s.err != nil {
		return nil, false, s.err
	}
	t, ok := s.tasks[id]
	return t, ok, nil
}

func (s *stubJobReader) ParentGeneration(context.Context, string) (int64, error) {
	if s.err != nil {
		return 0, s.err
	}
	return 1, nil
}

func TestRoundRunningAndCompletionOwedPropagateJobReadErrors(t *testing.T) {
	readErr := errors.New("sqlite busy")
	jobs := &stubJobReader{
		tasks: map[string]*api.WorkerTask{
			"job-running": {ID: "job-running", Status: api.WorkerStatusRunning},
			"job-done":    {ID: "job-done", Status: api.WorkerStatusComplete, ResultDisposition: api.WorkerResultOpen},
		},
		err: readErr,
	}
	results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Tasks: jobs})

	// RoundRunning keeps notices on read error and reports actual state on good reads.
	if running, err := results.RoundRunning(t.Context(), "job-running"); !errors.Is(err, readErr) || !running {
		t.Fatalf("RoundRunning on read error = (%v, %v), want (true, %v)", running, err, readErr)
	}
	if owed, _, err := results.CompletionOwed(t.Context(), "coord", "job-done"); !errors.Is(err, readErr) || !owed {
		t.Fatalf("CompletionOwed on task read error = (%v, %v), want (true, %v)", owed, err, readErr)
	}
	if _, err := results.ObserveCompletion(t.Context(), "coord", "job-done"); !errors.Is(err, readErr) {
		t.Fatalf("ObserveCompletion on task read error = %v, want %v", err, readErr)
	}

	jobs.err = nil
	if running, err := results.RoundRunning(t.Context(), "job-running"); err != nil || !running {
		t.Fatalf("RoundRunning running = (%v, %v), want (true, nil)", running, err)
	}
	if running, err := results.RoundRunning(t.Context(), "job-done"); err != nil || running {
		t.Fatalf("RoundRunning completed = (%v, %v), want (false, nil)", running, err)
	}
	if running, err := results.RoundRunning(t.Context(), "job-missing"); err != nil || running {
		t.Fatalf("RoundRunning missing = (%v, %v), want (false, nil)", running, err)
	}

	// CompletionOwed uses ResultFacts as its single source without falling back to Tasks.
	jobs.readCalls = 0
	results.SetResultFacts(func(_ context.Context, _ string) (string, bool, bool, error) {
		return "", false, false, nil
	})
	owed, facts, err := results.CompletionOwed(t.Context(), "coord", "job-done")
	if err != nil || !owed || facts.Disposition != "none" {
		t.Fatalf("CompletionOwed with ok=false ResultFacts = (owed=%v, facts=%+v, err=%v)", owed, facts, err)
	}
	if jobs.readCalls != 0 {
		t.Fatalf("CompletionOwed fell back to Tasks %d times when ResultFacts was configured", jobs.readCalls)
	}
}
