package worker

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type proofCountSessions struct {
	proofCalls    atomic.Int32
	terminalCalls atomic.Int32
	armedJobs     []string
	proofErr      error
}

func (s *proofCountSessions) RecordTerminalProof(context.Context, string, string, string) error {
	s.proofCalls.Add(1)
	return s.proofErr
}

type outcomeCountRecorder struct {
	completeCalls atomic.Int32
}

func (r *outcomeCountRecorder) OnWorkerComplete(context.Context, string, api.WorkerResult) error {
	r.completeCalls.Add(1)
	return nil
}

func (*outcomeCountRecorder) OnWorkerFailed(context.Context, string, error) error { return nil }

type noTaskSessions struct{ *proofCountSessions }

func (*noTaskSessions) TaskByID(_ context.Context, _ string) (workeroutcomes.SummaryInput, bool, error) {
	return workeroutcomes.SummaryInput{}, false, nil
}

func (s *proofCountSessions) TaskByID(_ context.Context, _ string) (workeroutcomes.SummaryInput, bool, error) {
	return workeroutcomes.SummaryInput{
		ParentSessionID: "parent-1",
		LegID:           "",
		DelegationID:    "",
	}, true, nil
}

func (*proofCountSessions) ProjectResult(_ context.Context, _ workeroutcomes.SummaryInput, result api.WorkerResult) (string, error) {
	return result.Status, nil
}

func (*proofCountSessions) ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error {
	return nil
}

func (s *proofCountSessions) Terminal(context.Context, string, string) {
	s.terminalCalls.Add(1)
}

func (s *proofCountSessions) Arm(_ context.Context, _ string, jobID string) {
	s.armedJobs = append(s.armedJobs, jobID)
}

// Only work that completed latches the parent checklist; a partial, failed,
// or cancelled leg has closed nothing and its resume must not be blocked.
func TestOnlyCompletedWorkArmsTheProgressLatch(t *testing.T) {
	for _, tc := range []struct {
		status string
		armed  bool
	}{
		{"complete", true},
		{"open", true},
		{"partial", false},
		{"needs_decision", false},
		{"cancelled", false},
	} {
		t.Run(tc.status, func(t *testing.T) {
			sessions := &proofCountSessions{}
			bridge := &SessionOutcomeBridge{Workers: sessions, Results: sessions, Closure: sessions}
			if err := bridge.OnWorkerComplete(t.Context(), "job-1", api.WorkerResult{Status: tc.status}); err != nil {
				t.Fatalf("OnWorkerComplete: %v", err)
			}
			if armed := len(sessions.armedJobs) == 1 && sessions.armedJobs[0] == "job-1"; armed != tc.armed {
				t.Fatalf("%s armed jobs = %v want armed=%v", tc.status, sessions.armedJobs, tc.armed)
			}
		})
	}
	sessions := &proofCountSessions{}
	bridge := &SessionOutcomeBridge{Workers: sessions, Results: sessions, Closure: sessions}
	if err := bridge.OnWorkerFailed(t.Context(), "job-1", errors.New("provider failed")); err != nil {
		t.Fatalf("OnWorkerFailed: %v", err)
	}
	if len(sessions.armedJobs) != 0 {
		t.Fatalf("failed worker armed %v", sessions.armedJobs)
	}
}

func TestOnWorkerCompleteRecordsTerminalProofOnce(t *testing.T) {
	sessions := &proofCountSessions{}
	bridge := &SessionOutcomeBridge{Workers: sessions, Results: sessions, Closure: sessions}
	ctx := context.Background()
	result := api.WorkerResult{Status: "complete"}
	if err := bridge.OnWorkerComplete(ctx, "job-1", result); err != nil {
		t.Fatalf("OnWorkerComplete: %v", err)
	}
	if got := sessions.proofCalls.Load(); got != 1 {
		t.Fatalf("RecordWorkerTerminalProofAfterQueueComplete calls = %d want 1", got)
	}
}

func TestOnWorkerCompleteStopsBeforeInnerWhenProofFails(t *testing.T) {
	proofErr := errors.New("workflow run revision conflict")
	sessions := &proofCountSessions{proofErr: proofErr}
	inner := &outcomeCountRecorder{}
	bridge := &SessionOutcomeBridge{Workers: sessions, Results: sessions, Closure: sessions, Inner: inner}
	err := bridge.OnWorkerComplete(t.Context(), "job-1", api.WorkerResult{Status: "complete"})
	if err == nil {
		t.Fatal("terminal proof failure must still surface as an error")
	}
	if !errors.Is(err, proofErr) {
		t.Fatalf("error = %v want it to wrap %v", err, proofErr)
	}
	if got := inner.completeCalls.Load(); got != 0 {
		t.Fatalf("inner completion calls = %d want 0 before proof settles", got)
	}
}

func TestOnWorkerCompleteStillSettlesInnerRecorderWithoutSessionTask(t *testing.T) {
	inner := &outcomeCountRecorder{}
	bridge := &SessionOutcomeBridge{
		Workers: &noTaskSessions{proofCountSessions: &proofCountSessions{}},
		Results: &noTaskSessions{proofCountSessions: &proofCountSessions{}},
		Inner:   inner,
	}
	if err := bridge.OnWorkerComplete(t.Context(), "job-1", api.WorkerResult{Status: "complete"}); err != nil {
		t.Fatalf("OnWorkerComplete: %v", err)
	}
	if got := inner.completeCalls.Load(); got != 1 {
		t.Fatalf("inner completion calls = %d want 1", got)
	}
}

func TestOnWorkerCompleteRecordsProofForDelegationLeg(t *testing.T) {
	sessions := &proofCountSessions{}
	leg := &legSessions{
		proofCountSessions: sessions,
		legID:              "leg-1",
	}
	bridge := &SessionOutcomeBridge{Workers: leg, Results: leg, Closure: leg}
	ctx := context.Background()
	result := api.WorkerResult{Status: "complete"}
	if err := bridge.OnWorkerComplete(ctx, "job-2", result); err != nil {
		t.Fatalf("OnWorkerComplete: %v", err)
	}
	if got := sessions.proofCalls.Load(); got != 1 {
		t.Fatalf("proof calls = %d want 1 for delegation leg", got)
	}
}

type legSessions struct {
	*proofCountSessions
	legID string
}

func (s *legSessions) TaskByID(_ context.Context, _ string) (workeroutcomes.SummaryInput, bool, error) {
	return workeroutcomes.SummaryInput{
		ParentSessionID: "parent-1",
		LegID:           s.legID,
		DelegationID:    "dep-1",
	}, true, nil
}

type partWakeBridgeMock struct {
	mu           sync.Mutex
	tasks        map[string]workeroutcomes.SummaryInput
	watchWakes   []string
	projectedJob []string
}

func (m *partWakeBridgeMock) TaskByID(_ context.Context, jobID string) (workeroutcomes.SummaryInput, bool, error) {
	task, ok := m.tasks[jobID]
	return task, ok, nil
}
func (m *partWakeBridgeMock) ProjectResult(_ context.Context, task workeroutcomes.SummaryInput, res api.WorkerResult) (string, error) {
	m.mu.Lock()
	m.projectedJob = append(m.projectedJob, task.JobID)
	m.mu.Unlock()
	return res.Status, nil
}
func (m *partWakeBridgeMock) ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error {
	return nil
}
func (m *partWakeBridgeMock) RecordTerminalProof(context.Context, string, string, string) error {
	return nil
}
func (m *partWakeBridgeMock) Terminal(context.Context, string, string) {}
func (m *partWakeBridgeMock) Arm(context.Context, string, string)      {}

// A part its worker carries on from is projected and told to no watch.
func TestContinuingPartReachesNoWatch(t *testing.T) {
	ctx := context.Background()
	mock := &partWakeBridgeMock{
		tasks: map[string]workeroutcomes.SummaryInput{
			"read-part": {
				ParentSessionID: "parent-1",
				JobID:           "read-part",
				WorkerRecordID:  "w-read",
				Round:           1,
				NextRound:       2,
				ResultHandle:    "res-read-1",
			},
			"write-part": {
				ParentSessionID: "parent-1",
				JobID:           "write-part",
				WorkerRecordID:  "w-write",
				Round:           1,
				NextRound:       2,
				ResultHandle:    "res-write-1",
			},
			"leg-part": {
				ParentSessionID: "parent-1",
				JobID:           "leg-part",
				LegID:           "leg-1",
				WorkerRecordID:  "w-leg",
				Round:           1,
				NextRound:       2,
				ResultHandle:    "res-leg-1",
			},
			"leg-refused": {
				ParentSessionID: "parent-1",
				JobID:           "leg-refused",
				LegID:           "leg-1",
				WorkerRecordID:  "w-leg",
				Round:           2,
				NextRefused:     api.WorkerRoundNextRefusedResultsWaiting,
				ResultHandle:    "res-leg-2",
			},
			"leg-complete": {
				ParentSessionID: "parent-1",
				JobID:           "leg-complete",
				LegID:           "leg-1",
				WorkerRecordID:  "w-leg",
				Round:           3,
				ResultHandle:    "res-leg-3",
			},
		},
	}
	bridge := &SessionOutcomeBridge{
		Workers: mock,
		Results: mock,
		Closure: mock,
		OnWorkerWatchTerminal: func(_ context.Context, _, jobID, _, _ string) error {
			mock.mu.Lock()
			mock.watchWakes = append(mock.watchWakes, jobID)
			mock.mu.Unlock()
			return nil
		},
	}

	partResult := api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusPartial),
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
	}
	for _, jobID := range []string{"read-part", "write-part", "leg-part"} {
		if err := bridge.OnWorkerComplete(ctx, jobID, partResult); err != nil {
			t.Fatalf("OnWorkerComplete(%s): %v", jobID, err)
		}
	}
	if len(mock.projectedJob) != 3 {
		t.Fatalf("projected notices = %d, want 3", len(mock.projectedJob))
	}
	if len(mock.watchWakes) != 0 {
		t.Fatalf("continuing parts reached watches: %v", mock.watchWakes)
	}

	testutil.FailErr(t, "deliver a refused continuation", bridge.OnWorkerComplete(ctx, "leg-refused", partResult))
	testutil.FailErr(t, "deliver a finished assignment", bridge.OnWorkerComplete(ctx, "leg-complete", api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusComplete),
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	}))
	if want := []string{"leg-refused", "leg-complete"}; !slices.Equal(mock.watchWakes, want) {
		t.Fatalf("watches were told of %v, want %v", mock.watchWakes, want)
	}
}

type stubWorkerWatchResultProjection struct {
	task workeroutcomes.SummaryInput
}

func (s stubWorkerWatchResultProjection) TaskByID(_ context.Context, _ string) (workeroutcomes.SummaryInput, bool, error) {
	return s.task, true, nil
}

func (s stubWorkerWatchResultProjection) ProjectResult(_ context.Context, _ workeroutcomes.SummaryInput, r api.WorkerResult) (string, error) {
	return r.Status, nil
}

func (s stubWorkerWatchResultProjection) ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error {
	return nil
}

func (s stubWorkerWatchResultProjection) RecordTerminalProof(context.Context, string, string, string) error {
	return nil
}

// A job's watches are settled on every outcome except a parked one, and a
// failure to settle them fails the delivery so it is retried.
func TestSessionOutcomeBridgeSettlesWatchesOfEveryEndedJob(t *testing.T) {
	outcomes := map[string]struct {
		deliver     func(*SessionOutcomeBridge) error
		wantSettled bool
	}{
		"failed": {func(b *SessionOutcomeBridge) error { return b.OnWorkerFailed(t.Context(), "job-1", errors.New("boom")) }, true},
	}
	for _, status := range []api.WorkerSummaryStatus{
		api.WorkerSummaryStatusComplete, api.WorkerSummaryStatusPartial, api.WorkerSummaryStatusCanceled, api.WorkerSummaryStatusNeedsDecision,
	} {
		outcomes[string(status)] = struct {
			deliver     func(*SessionOutcomeBridge) error
			wantSettled bool
		}{func(b *SessionOutcomeBridge) error {
			return b.OnWorkerComplete(t.Context(), "job-1", api.WorkerResult{Status: string(status)})
		}, status != api.WorkerSummaryStatusNeedsDecision}
	}
	settleErr := errors.New("watch store unavailable")
	for name, tc := range outcomes {
		t.Run(name, func(t *testing.T) {
			var fault error
			var settled []string
			bridge := &SessionOutcomeBridge{
				Results: stubWorkerWatchResultProjection{task: workeroutcomes.SummaryInput{
					JobID: "job-1", ParentSessionID: "parent-1", ChildSessionID: "child-1",
				}},
				OnJobSettled: func(_ context.Context, childSessionID, jobID string) error {
					settled = append(settled, childSessionID+"/"+jobID)
					return fault
				},
			}
			testutil.FailErr(t, "deliver", tc.deliver(bridge))
			if got := len(settled) == 1 && settled[0] == "child-1/job-1"; got != tc.wantSettled {
				t.Fatalf("settled = %v, want settled=%v", settled, tc.wantSettled)
			}
			fault = settleErr
			if err := tc.deliver(bridge); tc.wantSettled && !errors.Is(err, settleErr) {
				t.Fatalf("delivery error = %v, want %v", err, settleErr)
			}
		})
	}
}
