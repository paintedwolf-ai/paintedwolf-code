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
	"github.com/lycaon/lycaon/internal/workerrecords"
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
	reading := ReadingFromHistory(f.History)
	state.WrapupGatesLoaded = true
	state.BatchReadyForSynthesis = workeroutcomes.BatchReadyForSynthesis(state, reading, snapshot, true, true)
	state.OpenRepairSinceUserIntent = workeroutcomes.OpenRepair(reading, false)
	state.ProgressOpenCount = snapshot.OpenStepCount()
	state.ProgressMissing = snapshot.Missing()
	return state
}

// ReadingFromHistory reads each worker's latest round from replayed summaries.
func ReadingFromHistory(history []api.Message) workeroutcomes.ParentReading {
	reading := workeroutcomes.ParentReading{Known: true}
	at := map[string]int{}
	for _, msg := range history {
		ws := msg.WorkerSummary
		if ws == nil {
			continue
		}
		job := &api.WorkerTask{ID: ws.WorkerID, Status: api.WorkerStatusComplete, Result: &api.WorkerResult{
			Status: string(ws.Status), CompletionReport: &api.WorkerCompletionReport{},
		}}
		switch ws.Status {
		case api.WorkerSummaryStatusFailed:
			job.Status = api.WorkerStatusFailed
		case api.WorkerSummaryStatusCanceled:
			job.Status = api.WorkerStatusCanceled
		case api.WorkerSummaryStatusNeedsDecision, api.WorkerSummaryStatusHeld:
			job.Status = api.WorkerStatusHeld
		case api.WorkerSummaryStatusComplete, api.WorkerSummaryStatusPartial, api.WorkerSummaryStatusOpen:
		}
		if env, ok := workercompletion.ParseMessageEnvelope(msg); ok {
			job.Result.CompletionReport.LegStatus = api.CompletionLegStatus(env.Report.LegStatus)
		}
		round := workerrecords.Round{
			JobID: ws.WorkerID, Ordinal: int64(ws.Round), SettledAt: "2026-01-01T00:00:00Z",
			NextRound: int64(ws.NextRound), NextRefused: ws.NextRefused,
		}
		worker := workeroutcomes.WorkerReading{
			Key:  workeroutcomes.WorkerRoundKey{WorkerID: ws.WorkerRecordID, Ordinal: round.Ordinal, JobID: ws.WorkerID},
			Need: workeroutcomes.NeedOf(false, round, job, workerrecords.Disposition{}),
		}
		id := ws.WorkerRecordID
		if id == "" {
			id = ws.WorkerID
		}
		i, seen := at[id]
		switch {
		case !seen:
			at[id] = len(reading.Workers)
			reading.Workers = append(reading.Workers, worker)
		case round.Ordinal >= reading.Workers[i].Key.Ordinal:
			reading.Workers[i] = worker
		}
	}
	return reading
}

func fixtureDir(t *testing.T) string {
	t.Helper()
	file := testpath.CallerFile()
	return filepath.Dir(file)
}
