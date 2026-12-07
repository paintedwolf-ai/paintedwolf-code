package surface

import (
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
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

// ResultsPending returns the live count of delivered or overlay-pending worker results.
func ResultsPending(state ImplementSessionState) int {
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
	cleared.PendingOverlayIDs = nil

	var clearedHistory []api.Message
	if len(history) > 0 {
		clearedHistory = make([]api.Message, 0, len(history))
		for _, msg := range history {
			if msg.Role == api.MessageRoleUser && msg.Kind == api.MessageKindHostKick && msg.HostSignalID == anchor.WorkerTaskFinished.String() {
				continue
			}
			clearedHistory = append(clearedHistory, msg)
		}
	}

	facts := ComputeSurfaceFacts(runCtx, sess, clearedHistory, cleared)
	facts.WorkerTaskFinishedTurn = false
	ev, err := EvaluateFlow(table, facts)
	if err != nil {
		return false
	}
	return SurfaceAdmitsProductWrites(ev.SurfaceID)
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
	case ExecutionModeFamilyInvestigate, ExecutionModeFamilyOrchestrate, ExecutionModeFamilyWrapup:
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
