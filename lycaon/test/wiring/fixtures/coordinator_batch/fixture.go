package coordinatorbatch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/pkg/api"
)

// IncidentReplayFixture captures one transcript and scaffold snapshot.
type IncidentReplayFixture struct {
	CaptureID       string `json:"capture_id"`
	ParentSessionID string `json:"parent_session_id"`
	Description     string `json:"description"`
	History         []api.Message
	LoopWakeState   struct {
		BatchPhase        string   `json:"batch_phase"`
		BatchSeq          int      `json:"batch_seq"`
		WorkersInFlight   int      `json:"workers_in_flight"`
		PendingOverlayIDs []string `json:"pending_overlay_ids"`
	} `json:"loop_wake_state"`
	ProgressRows []progress.Row `json:"progress_rows"`
}

type incidentReplayJSON struct {
	CaptureID       string          `json:"capture_id"`
	ParentSessionID string          `json:"parent_session_id"`
	Description     string          `json:"description"`
	History         []api.Message   `json:"history"`
	LoopWakeState   json.RawMessage `json:"loop_wake_state"`
	ProgressRows    []progress.Row  `json:"progress_rows"`
}

// Load reads the incident replay fixture from disk.
func Load(t *testing.T) IncidentReplayFixture {
	t.Helper()
	path := filepath.Join(fixtureDir(t), "batch_wake_replay.json")
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read incident replay fixture", err)

	var wire incidentReplayJSON
	testutil.FailErr(t, "unmarshal incident replay fixture", json.Unmarshal(raw, &wire))

	var out IncidentReplayFixture
	out.CaptureID = wire.CaptureID
	out.ParentSessionID = wire.ParentSessionID
	out.Description = wire.Description
	out.History = wire.History
	out.ProgressRows = wire.ProgressRows
	testutil.FailErr(t, "unmarshal loop_wake_state", json.Unmarshal(wire.LoopWakeState, &out.LoopWakeState))
	return out
}

// ImplementSessionState returns the scaffold snapshot from the fixture with wrapup gates computed.
func (f IncidentReplayFixture) ImplementSessionState() surface.ImplementSessionState {
	state := surface.ImplementSessionState{
		BatchPhase:        f.LoopWakeState.BatchPhase,
		BatchSeq:          f.LoopWakeState.BatchSeq,
		WorkersInFlight:   f.LoopWakeState.WorkersInFlight,
		PendingOverlayIDs: append([]string(nil), f.LoopWakeState.PendingOverlayIDs...),
	}
	snapshot := progress.NewSnapshot("", f.ProgressRows...)
	rounds := roundsFromReplayHistory(f.History, f.LoopWakeState.PendingOverlayIDs)
	state.WrapupGatesLoaded = true
	state.BatchReadyForSynthesis = workeroutcomes.BatchReadyForSynthesis(state, rounds, snapshot, true, true)
	state.OpenRepairSinceUserIntent = workeroutcomes.OpenRepair(rounds, false)
	state.ProgressOpenCount = snapshot.OpenStepCount()
	state.ProgressMissing = snapshot.Missing()
	return state
}

func roundsFromReplayHistory(history []api.Message, pendingOverlays []string) []workeroutcomes.WorkerRoundFact {
	pending := make(map[string]struct{}, len(pendingOverlays))
	for _, id := range pendingOverlays {
		pending[id] = struct{}{}
	}
	var rounds []workeroutcomes.WorkerRoundFact
	for _, msg := range history {
		ws := msg.WorkerSummary
		if ws == nil {
			continue
		}
		jobStatus := api.WorkerStatusComplete
		settled := true
		switch ws.Status {
		case api.WorkerSummaryStatusFailed:
			jobStatus = api.WorkerStatusFailed
		case api.WorkerSummaryStatusCanceled:
			jobStatus = api.WorkerStatusCanceled
		case api.WorkerSummaryStatusNeedsDecision, api.WorkerSummaryStatusHeld:
			jobStatus = api.WorkerStatusHeld
			settled = false
		case api.WorkerSummaryStatusComplete, api.WorkerSummaryStatusPartial, api.WorkerSummaryStatusOpen:
		}
		var legStatus string
		if env, ok := workercompletion.ParseMessageEnvelope(msg); ok {
			legStatus = env.Report.LegStatus
		}
		fact := workeroutcomes.WorkerRoundFact{
			WorkerRecordID: ws.WorkerRecordID,
			JobID:          ws.WorkerID,
			Round:          ws.Round,
			Settled:        settled,
			JobStatus:      jobStatus,
			NextRound:      ws.NextRound,
			NextRefused:    ws.NextRefused,
			Result: &api.WorkerResult{
				Status:           string(ws.Status),
				NextRound:        ws.NextRound,
				NextRefused:      ws.NextRefused,
				CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatus(legStatus)},
			},
		}
		if _, isPending := pending[ws.WorkerID]; isPending {
			fact.CheckpointID = "replay-checkpoint"
		}
		rounds = append(rounds, fact)
	}
	return rounds
}

func fixtureDir(t *testing.T) string {
	t.Helper()
	file := testpath.CallerFile()
	return filepath.Dir(file)
}
