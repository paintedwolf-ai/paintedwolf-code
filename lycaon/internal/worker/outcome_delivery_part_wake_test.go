package worker

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

type legWakeCall struct {
	legID       string
	round       int
	resultID    string
	legFinished bool
}

type partWakeBridgeMock struct {
	mu           sync.Mutex
	tasks        map[string]workeroutcomes.SummaryInput
	shouldNudge  bool
	legWakes     []legWakeCall
	afterWakes   []string
	watchWakes   []string
	projectedJob []string
}

func (m *partWakeBridgeMock) TaskByID(jobID string) (workeroutcomes.SummaryInput, bool) {
	task, ok := m.tasks[jobID]
	return task, ok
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
func (m *partWakeBridgeMock) EnvelopeForTerminal(context.Context, string, string) anchor.Envelope {
	return anchor.Envelope{}
}
func (m *partWakeBridgeMock) Terminal(context.Context, string, string) {}
func (m *partWakeBridgeMock) AfterTerminal(_ context.Context, _, jobID string, _ anchor.Envelope) {
	m.mu.Lock()
	m.afterWakes = append(m.afterWakes, jobID)
	m.mu.Unlock()
}
func (m *partWakeBridgeMock) NudgeLegFinished(_ context.Context, _ string, _ time.Time, legID string, round int, resultID string, legFinished bool) {
	m.mu.Lock()
	m.legWakes = append(m.legWakes, legWakeCall{legID: legID, round: round, resultID: resultID, legFinished: legFinished})
	m.mu.Unlock()
}
func (m *partWakeBridgeMock) ShouldNudge(context.Context, string, string, string) bool {
	return m.shouldNudge
}
func (m *partWakeBridgeMock) Arm(context.Context, string, string) {}

// I29 (PR 1) & I14: Continuing parts with next_round project their notices but
// cause zero coordinator turns across read workers, write workers, and workflow
// legs; completion or refusal wakes once, and leg notices carry round, result,
// and leg_finished accurately.
func TestOnWorkerCompletePartCausesZeroTurnsAcrossWorkerKinds(t *testing.T) {
	ctx := context.Background()
	mock := &partWakeBridgeMock{
		shouldNudge: true,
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
		Loop:    mock,
		Results: mock,
		State:   mock,
		Closure: mock,
		OnWorkerWatchTerminal: func(_ context.Context, _, jobID, _, _ string) bool {
			mock.mu.Lock()
			mock.watchWakes = append(mock.watchWakes, jobID)
			mock.mu.Unlock()
			return false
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
	if len(mock.afterWakes) != 0 || len(mock.legWakes) != 0 || len(mock.watchWakes) != 0 {
		t.Fatalf("continuing parts caused wakes: after=%v leg=%v watch=%v", mock.afterWakes, mock.legWakes, mock.watchWakes)
	}

	// A refused part on the leg wakes with legFinished=false.
	if err := bridge.OnWorkerComplete(ctx, "leg-refused", partResult); err != nil {
		t.Fatalf("OnWorkerComplete(leg-refused): %v", err)
	}
	// Final completion on the leg wakes with legFinished=true.
	completeResult := api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusComplete),
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	}
	if err := bridge.OnWorkerComplete(ctx, "leg-complete", completeResult); err != nil {
		t.Fatalf("OnWorkerComplete(leg-complete): %v", err)
	}
	if len(mock.legWakes) != 2 {
		t.Fatalf("leg wakes = %+v, want 2", mock.legWakes)
	}
	if mock.legWakes[0].round != 2 || mock.legWakes[0].resultID != "res-leg-2" || mock.legWakes[0].legFinished {
		t.Fatalf("first leg wake = %+v, want round=2 result=res-leg-2 legFinished=false", mock.legWakes[0])
	}
	if mock.legWakes[1].round != 3 || mock.legWakes[1].resultID != "res-leg-3" || !mock.legWakes[1].legFinished {
		t.Fatalf("second leg wake = %+v, want round=3 result=res-leg-3 legFinished=true", mock.legWakes[1])
	}
}
