package surface

import (
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/pkg/api"
)

// SurfaceFacts is the typed fact bundle EvaluateFlow branches on.
type SurfaceFacts struct {
	HasComposeDraft                       bool
	ManifestBoundSurface                  string
	OverlayPromotePending                 int
	ChildSubroutineBlocksInvestigate      bool
	WorkflowDeclaredMode                  string
	InvestigateDefaultEligible            bool
	InvestigateHardBlock                  bool
	WorkersInFlight                       int
	WorkersDelivered                      int
	HostCycleTurn                         bool
	WorkerTaskFinishedTurn                bool
	HostLoopWakeTurn                      bool
	OpenRepairSinceUserIntent             bool
	BatchReadyForSynthesis                bool
	WrapupGatesLoaded                     bool
	VerifyUnverified                      bool
	VisibleUserTurn                       bool
	Posture                               string
	Mode                                  api.SessionMode
	ProgressHasOpenSteps                  bool
	ProgressMissing                       bool
	ProgressGatedToolAttemptedSinceIntent bool
	PhaseHostHeld                         bool
}

// ComputeSurfaceFacts collects every predicate coordinator-flow rules read via existing helpers.
func ComputeSurfaceFacts(
	runCtx api.CoordinatorRunContext,
	sess *api.Session,
	history []api.Message,
	state ImplementSessionState,
) SurfaceFacts {
	mode := api.SessionModeAgent
	if sess != nil && sess.Mode == api.SessionModeAsk {
		mode = api.SessionModeAsk
	}
	return SurfaceFacts{
		HasComposeDraft:                       runCtx.HasComposeDraft,
		ManifestBoundSurface:                  strings.TrimSpace(runCtx.PhaseCoordinatorSurface),
		OverlayPromotePending:                 len(state.PendingOverlayIDs),
		ChildSubroutineBlocksInvestigate:      childSubroutineBlocksInvestigate(runCtx),
		WorkflowDeclaredMode:                  normalizeWorkflowDeclaredMode(workflowDeclaredExecutionMode(runCtx)),
		InvestigateDefaultEligible:            workflowInvestigateEligible(runCtx),
		InvestigateHardBlock:                  investigateHardBlockActive(runCtx, history, state),
		WorkersInFlight:                       state.WorkersInFlight,
		WorkersDelivered:                      state.WorkersDelivered,
		HostCycleTurn:                         HostCycleTurn(history),
		WorkerTaskFinishedTurn:                WorkerTaskFinishedTurn(history),
		HostLoopWakeTurn:                      HostLoopWakeTurn(history),
		OpenRepairSinceUserIntent:             state.OpenRepairSinceUserIntent,
		BatchReadyForSynthesis:                state.BatchReadyForSynthesis,
		WrapupGatesLoaded:                     state.WrapupGatesLoaded,
		VerifyUnverified:                      state.VerifyUnverified,
		VisibleUserTurn:                       isVisibleUserTurn(history),
		Posture:                               postureString(sessionPosture(sess)),
		Mode:                                  mode,
		ProgressHasOpenSteps:                  state.ProgressOpenCount > 0,
		ProgressMissing:                       state.ProgressMissing,
		ProgressGatedToolAttemptedSinceIntent: state.ProgressGatedToolAttemptedSinceIntent,
		PhaseHostHeld:                         runCtx.PhaseHostHeld,
	}
}

// ResultsPending returns the live count of distinct outstanding worker results
// (the union of pending overlays and delivered workers awaiting coordinator action).
func ResultsPending(state ImplementSessionState) int {
	if len(state.DeliveredJobIDs) > 0 {
		seen := make(map[string]struct{}, len(state.PendingOverlayIDs)+len(state.DeliveredJobIDs))
		for _, id := range state.PendingOverlayIDs {
			if id = strings.TrimSpace(id); id != "" {
				seen[id] = struct{}{}
			}
		}
		for _, id := range state.DeliveredJobIDs {
			if id = strings.TrimSpace(id); id != "" {
				seen[id] = struct{}{}
			}
		}
		if len(seen) >= state.WorkersDelivered {
			return len(seen)
		}
		return state.WorkersDelivered
	}
	if len(state.PendingOverlayIDs) > state.WorkersDelivered {
		return len(state.PendingOverlayIDs)
	}
	return state.WorkersDelivered
}

// DirectWorkReturns reports whether the flow table selects a surface whose write
// scope admits product paths once every worker finishes and every result is settled.
func DirectWorkReturns(
	table FlowTable,
	runCtx api.CoordinatorRunContext,
	history []api.Message,
	state ImplementSessionState,
	sess *api.Session,
) bool {
	if len(table.Rules) == 0 {
		var err error
		table, err = ShippedCoordinatorFlowTable()
		if err != nil {
			return false
		}
	}
	cleared := state
	cleared.WorkersInFlight = 0
	cleared.WorkersDelivered = 0
	cleared.DeliveredJobIDs = nil
	cleared.PendingOverlayIDs = nil

	facts := computeSurfaceFactsWithOpts(runCtx, sess, history, cleared, true)
	ev, err := EvaluateFlow(table, facts)
	if err != nil {
		return false
	}
	return SurfaceAdmitsProductWrites(ev.SurfaceID)
}

func computeSurfaceFactsWithOpts(
	runCtx api.CoordinatorRunContext,
	sess *api.Session,
	history []api.Message,
	state ImplementSessionState,
	ignoreWorkerFinished bool,
) SurfaceFacts {
	mode := api.SessionModeAgent
	if sess != nil && sess.Mode == api.SessionModeAsk {
		mode = api.SessionModeAsk
	}
	workerFinished := !ignoreWorkerFinished && WorkerTaskFinishedTurn(history)
	hostLoopWake := HostLoopWakeTurn(history)
	return SurfaceFacts{
		HasComposeDraft:                       runCtx.HasComposeDraft,
		ManifestBoundSurface:                  strings.TrimSpace(runCtx.PhaseCoordinatorSurface),
		OverlayPromotePending:                 len(state.PendingOverlayIDs),
		ChildSubroutineBlocksInvestigate:      childSubroutineBlocksInvestigate(runCtx),
		WorkflowDeclaredMode:                  normalizeWorkflowDeclaredMode(workflowDeclaredExecutionMode(runCtx)),
		InvestigateDefaultEligible:            workflowInvestigateEligible(runCtx),
		InvestigateHardBlock:                  investigateHardBlockActiveWithOpts(runCtx, history, state, ignoreWorkerFinished),
		WorkersInFlight:                       state.WorkersInFlight,
		WorkersDelivered:                      state.WorkersDelivered,
		HostCycleTurn:                         hostLoopWake || workerFinished,
		WorkerTaskFinishedTurn:                workerFinished,
		HostLoopWakeTurn:                      hostLoopWake,
		OpenRepairSinceUserIntent:             state.OpenRepairSinceUserIntent,
		BatchReadyForSynthesis:                state.BatchReadyForSynthesis,
		WrapupGatesLoaded:                     state.WrapupGatesLoaded,
		VerifyUnverified:                      state.VerifyUnverified,
		VisibleUserTurn:                       isVisibleUserTurn(history),
		Posture:                               postureString(sessionPosture(sess)),
		Mode:                                  mode,
		ProgressHasOpenSteps:                  state.ProgressOpenCount > 0,
		ProgressMissing:                       state.ProgressMissing,
		ProgressGatedToolAttemptedSinceIntent: state.ProgressGatedToolAttemptedSinceIntent,
		PhaseHostHeld:                         runCtx.PhaseHostHeld,
	}
}

// AsMap emits the fact map the flow evaluator consumes (vars["gates"] convention).
func (f SurfaceFacts) AsMap() map[string]any {
	return map[string]any{
		FactHasComposeDraft:                       f.HasComposeDraft,
		FactManifestBoundSurface:                  f.ManifestBoundSurface,
		FactOverlayPromotePending:                 f.OverlayPromotePending,
		FactChildSubroutineBlocksInvestigate:      f.ChildSubroutineBlocksInvestigate,
		FactWorkflowDeclaredMode:                  f.WorkflowDeclaredMode,
		FactInvestigateDefaultEligible:            f.InvestigateDefaultEligible,
		FactInvestigateHardBlock:                  f.InvestigateHardBlock,
		FactWorkersInFlight:                       f.WorkersInFlight,
		FactWorkersDelivered:                      f.WorkersDelivered,
		FactHostCycleTurn:                         f.HostCycleTurn,
		FactWorkerTaskFinishedTurn:                f.WorkerTaskFinishedTurn,
		FactHostLoopWakeTurn:                      f.HostLoopWakeTurn,
		FactOpenRepairSinceUserIntent:             f.OpenRepairSinceUserIntent,
		FactBatchReadyForSynthesis:                f.BatchReadyForSynthesis,
		FactWrapupGatesLoaded:                     f.WrapupGatesLoaded,
		FactVerifyUnverified:                      f.VerifyUnverified,
		FactVisibleUserTurn:                       f.VisibleUserTurn,
		FactPosture:                               f.Posture,
		FactMode:                                  string(f.Mode),
		FactProgressHasOpenSteps:                  f.ProgressHasOpenSteps,
		FactProgressMissing:                       f.ProgressMissing,
		FactProgressGatedToolAttemptedSinceIntent: f.ProgressGatedToolAttemptedSinceIntent,
		FactPhaseHostHeld:                         f.PhaseHostHeld,
	}
}

func normalizeWorkflowDeclaredMode(mode string) string {
	mode = strings.TrimSpace(strings.ToLower(mode))
	switch mode {
	case surfacecatalog.ExecutionModeInvestigate, surfacecatalog.ExecutionModeOrchestrate, surfacecatalog.ExecutionModeWrapup:
		return mode
	default:
		return ""
	}
}

func postureString(posture api.SessionPosture) string {
	switch posture {
	case api.SessionPostureSpec:
		return "spec"
	case api.SessionPostureBuild:
		return "build"
	case api.SessionPostureOrchestrate:
		return "orchestrate"
	case api.SessionPostureVet:
		return "vet"
	default:
		return "build"
	}
}
