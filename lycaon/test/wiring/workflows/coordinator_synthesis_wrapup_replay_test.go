package workflows

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
	dealfinder "github.com/lycaon/lycaon/test/wiring/fixtures/synthesis_wrapup_deal_finder"
)

// Wrapup routing and tool availability follow structured state.
func TestCoordinatorSynthesisWrapupReplay(t *testing.T) {
	fix := dealfinder.Load(t)
	if fix.SessionID == "" {
		t.Fatal("fixture missing session_id")
	}
	if len(fix.Surface) == 0 || len(fix.GuardCases) == 0 {
		t.Fatalf("fixture has %d surface cases and %d guard cases; both must be non-empty", len(fix.Surface), len(fix.GuardCases))
	}
	refusals := 0
	for _, tc := range fix.GuardCases {
		if tc.WantCode != "" {
			refusals++
		}
	}
	if refusals == 0 {
		t.Fatal("fixture has no guard case that expects a refusal")
	}

	for _, tc := range fix.Surface {
		t.Run("surface/"+tc.Name, func(t *testing.T) {
			rounds := wrapupReplayRounds(tc.History, tc.State.PendingOverlayIDs)
			state := wrapupStateFromSnapshot(tc.State, rounds, tc.Progress, tc.WantVerifyPassed, tc.WantVerifyFailed)
			if got := workeroutcomes.BatchReadyForSynthesis(state, rounds, tc.Progress, true, tc.WantVerifyPassed); got != tc.WantBatchReady {
				t.Fatalf("BatchReadyForSynthesis = %v want %v", got, tc.WantBatchReady)
			}
			if got := workeroutcomes.OpenRepair(rounds, tc.WantVerifyFailed); got != tc.WantOpenRepair {
				t.Fatalf("OpenRepair = %v want %v", got, tc.WantOpenRepair)
			}

			profile := surface.ResolveTurnProfile(
				api.CoordinatorRunContext{WorkflowID: "implement", CurrentPhase: "work"},
				&api.Session{Posture: api.SessionPostureBuild},
				wiring.RoutingTurnHistory(tc.History, tc.UserPrompt),
				state,
			)
			if profile.SurfaceID != tc.WantSurface {
				t.Fatalf("surface = %q want %q", profile.SurfaceID, tc.WantSurface)
			}
		})
	}

	rejectFmt := wrapupReplayRejectFormatter(t)
	for _, tc := range fix.GuardCases {
		t.Run("guard/"+tc.Name, func(t *testing.T) {
			gc := oar.NewGuardContext()
			guard.ObserveCoordinatorSynthesisWrapupTool(tc.Surface, tc.Tool, tc.ToolOffered, gc)
			if tc.WantCode == "" {
				if len(gc.RejectData) != 0 {
					t.Fatalf("offered tool was rejected: %v", gc.RejectData)
				}
				return
			}
			// The guard records facts and reject data for policy evaluation.
			data, observed := gc.RejectData[tc.WantCode]
			if !observed {
				t.Fatalf("guard did not stamp reject data for %q; forbidden=%v", tc.WantCode, gc.Workflow.SynthesisWrapupToolForbidden)
			}
			if tc.WantCode == policycode.CoordinatorSynthesisWrapupOnly.String() && !gc.Workflow.SynthesisWrapupToolForbidden {
				t.Fatal("synthesis_wrapup_tool_forbidden fact is unset")
			}
			formatted, err := rejectFmt.Format(tc.WantCode, data)
			if err != nil {
				t.Fatalf("Format: %v", err)
			}
			if !strings.Contains(formatted, tc.WantCode) {
				t.Fatalf("formatted = %q want code %q", formatted, tc.WantCode)
			}
		})
	}
}

func wrapupStateFromSnapshot(snap dealfinder.SnapshotState, rounds []workeroutcomes.WorkerRoundFact, progressSnap progress.Snapshot, verifyPassed, verifyFailed bool) surface.ImplementSessionState {
	state := surface.ImplementSessionState{
		WorkersInFlight:   snap.WorkersInFlight,
		PendingOverlayIDs: snap.PendingOverlayIDs,
		BatchPhase:        snap.BatchPhase,
		WrapupGatesLoaded: true,
	}
	state.BatchReadyForSynthesis = workeroutcomes.BatchReadyForSynthesis(state, rounds, progressSnap, true, verifyPassed)
	state.OpenRepairSinceUserIntent = workeroutcomes.OpenRepair(rounds, verifyFailed)
	return state
}

func wrapupReplayRounds(history []api.Message, pendingOverlays []string) []workeroutcomes.WorkerRoundFact {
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
		var legStatus api.CompletionLegStatus
		if env, ok := workercompletion.ParseMessageEnvelope(msg); ok {
			legStatus = api.CompletionLegStatus(env.Report.LegStatus)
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
				CompletionReport: &api.WorkerCompletionReport{LegStatus: legStatus},
			},
		}
		if _, isPending := pending[ws.WorkerID]; isPending {
			fact.CheckpointID = "replay-checkpoint"
		}
		rounds = append(rounds, fact)
	}
	return rounds
}

func wrapupReplayRejectFormatter(t *testing.T) *guidance.StaticRejectFormatter {
	t.Helper()
	cfg, err := guidance.LoadHintConfigStock()
	if err != nil {
		t.Fatalf("LoadHintConfig: %v", err)
	}
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	return guidance.NewStaticRejectFormatter(cfg)
}
