package turnguards

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// CheckReportEligibility evaluates the shared assignment report eligibility
// decision and returns the compact versioned disposition for promptloop
// revalidation and turn settlement.
func (m *Service) CheckReportEligibility(
	ctx context.Context,
	sess *api.Session,
	history []api.Message,
	surfaceID string,
	turnTools []string,
) *promptresult.EligibilityDisposition {
	if m == nil || sess == nil {
		return nil
	}
	decision, _ := m.evaluateFinishEligibility(ctx, sess, history, surfaceID, turnTools)
	disp := decision.Disposition()
	if disp.AllowsBlockedReport() {
		disp.TurnTools = slices.Clone(turnTools)
	}
	return disp
}

func (m *Service) evaluateFinishEligibility(
	ctx context.Context,
	sess *api.Session,
	history []api.Message,
	surfaceID string,
	turnTools []string,
) (workeroutcomes.ReportEligibilityDecision, surface.ImplementSessionState) {
	if m == nil || sess == nil {
		return workeroutcomes.ReportEligibilityDecision{
			Status:   promptresult.EligibilityStatusExempt,
			Eligible: true,
		}, surface.ImplementSessionState{}
	}

	var sr workeroutcomes.SessionReading
	if m.state != nil {
		sr = m.state.ForSessionWithReading(ctx, sess)
	}
	implState := sr.State

	snap := sr.Progress
	progressReadFailed := sr.ProgressErr != nil

	runID := strings.TrimSpace(snap.RunID)
	if runID == "" && m.workflows != nil && m.workflows.Runs != nil {
		if run, err := m.workflows.Runs.ActiveBySession(ctx, sess.ID); err == nil && run != nil {
			runID = strings.TrimSpace(run.ID)
		}
	}
	intentID := currentIntentID(history)

	progressVersion, progressVersionOK := progressVersionInt64(snap.DocumentVersion())
	if !progressVersionOK {
		progressReadFailed = true
	}

	var inputs workeroutcomes.EligibilityInputs
	if m.state == nil {
		inputs = workeroutcomes.EligibilityInputs{
			ProjectID:            sess.ProjectID,
			CoordinatorSessionID: sess.ID,
			ProgressVersion:      progressVersion,
			RunID:                runID,
			IntentID:             intentID,
			Known:                false,
			Unknown: &workeroutcomes.ReadUnknownError{
				Kind:      workeroutcomes.ReadUnknownMissingDependencies,
				ProjectID: sess.ProjectID,
				SessionID: sess.ID,
				Detail:    "turnguards state reader is not configured",
			},
		}
	} else if sr.ParentErr != nil {
		unknownErr, ok := workeroutcomes.IsReadUnknown(sr.ParentErr)
		if !ok {
			unknownErr = &workeroutcomes.ReadUnknownError{
				Kind:      workeroutcomes.ReadUnknownReadFailed,
				ProjectID: sess.ProjectID,
				SessionID: sess.ID,
				Err:       sr.ParentErr,
			}
		}
		inputs = workeroutcomes.EligibilityInputs{
			ProjectID:            sess.ProjectID,
			CoordinatorSessionID: sess.ID,
			ProgressVersion:      progressVersion,
			RunID:                runID,
			IntentID:             intentID,
			Known:                false,
			Unknown:              unknownErr,
		}
	} else {
		inputs = sr.Parent.EligibilityInputs(progressVersion, runID, intentID)
	}

	var reportPhaseActive bool
	if m.workflows != nil && m.workflows.Policy != nil {
		phaseState := m.workflows.Policy.ActivePhaseGuardState(ctx, sess.ID)
		reportPhaseActive = phaseState.ReportPhaseDeclared && !phaseState.ReportCloseoutPending
	}
	var blockedVerificationRowIDs map[string]struct{}
	if m.Verification != nil {
		blockedVerificationRowIDs = m.Verification.CurrentFailedVerificationRowIDs(ctx, sess, snap)
	}

	hostCycleTurn := surface.HostCycleTurn(history)
	surfaceMayFinish := guard.SurfaceFinishesWithUserProse(surfaceID)
	directSideReply := !isUserContinuationTurn(history) &&
		hasPriorUserIntent(history) &&
		classifyTurnAdoption(history, turnTools) == turnAdoptionNone

	req := workeroutcomes.ReportEligibilityRequest{
		Inputs:                    inputs,
		Progress:                  snap,
		ProgressReadFailed:        progressReadFailed,
		SurfaceMayFinish:          surfaceMayFinish,
		HostCycleTurn:             hostCycleTurn,
		DirectUserSideReply:       directSideReply,
		WorkerChild:               sess.IsWorkerChild(),
		AskMode:                   sess.Mode == api.SessionModeAsk,
		PendingUserInput:          implState.PendingUserInput,
		ReportPhaseActive:         reportPhaseActive,
		BlockedVerificationRowIDs: blockedVerificationRowIDs,
	}
	decision := workeroutcomes.EvaluateReportEligibility(req)
	return decision, implState
}

func progressVersionInt64(v uint64) (int64, bool) {
	if v > math.MaxInt64 {
		return 0, false
	}
	return int64(v), true
}

func currentIntentID(history []api.Message) string {
	if msg, ok := api.LastUserIntentMessage(history); ok {
		if id := strings.TrimSpace(msg.ID); id != "" {
			return id
		}
	}
	return fmt.Sprintf("boundary:%d", api.UserIntentBoundary(history))
}

// isUserContinuationTurn reports whether the latest user-role message is an
// adopted user continuation rather than a fresh direct user turn.
func isUserContinuationTurn(history []api.Message) bool {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role != api.MessageRoleUser {
			continue
		}
		if api.IsInternalTranscriptMessage(history[i]) || api.IsWorkflowBoundaryMessage(history[i]) {
			continue
		}
		return history[i].Kind == api.MessageKindUserContinuation
	}
	return false
}

// hasPriorUserIntent reports whether an earlier visible user intent exists
// before the current user intent boundary, indicating a prior assignment that
// a new direct user turn has not necessarily adopted.
func hasPriorUserIntent(history []api.Message) bool {
	since := api.UserIntentBoundary(history)
	if since <= 1 {
		return false
	}
	for i := 0; i < since-1; i++ {
		if api.IsUserIntentMessage(history[i]) {
			return true
		}
	}
	return false
}

type turnAdoptionState uint8

const (
	turnAdoptionNone turnAdoptionState = iota
	turnAdoptionAdopted
	turnAdoptionUnknown
)

// Only a known absence of assignment effects permits a side reply.
func classifyTurnAdoption(history []api.Message, turnTools []string) turnAdoptionState {
	since := api.UserIntentBoundary(history)
	issuedCalls := map[string]struct{}{}
	settledCalls := map[string]struct{}{}
	toolResults := 0
	unknown := false
	for i := since; i < len(history); i++ {
		msg := history[i]
		if msg.ProgressUpdate != nil || msg.Kind == api.MessageKindProgressUpdate {
			return turnAdoptionAdopted
		}
		if msg.Role == api.MessageRoleAssistant {
			for _, tc := range msg.ToolCalls {
				if id := strings.TrimSpace(tc.ID); id != "" {
					issuedCalls[id] = struct{}{}
				} else {
					unknown = true
				}
			}
		}
		if msg.Role != api.MessageRoleTool {
			continue
		}
		if msg.ToolResult == nil {
			unknown = true
			continue
		}
		toolResults++
		if callID := strings.TrimSpace(msg.ToolResult.ToolCallID); callID != "" {
			settledCalls[callID] = struct{}{}
		}
		switch classifyToolResultAdoption(msg.ToolResult) {
		case turnAdoptionAdopted:
			return turnAdoptionAdopted
		case turnAdoptionNone:
			continue
		default:
			unknown = true
		}
	}
	for callID := range issuedCalls {
		if _, ok := settledCalls[callID]; !ok {
			unknown = true
			break
		}
	}
	if len(turnTools) > 0 && toolResults == 0 {
		unknown = true
	}
	if unknown {
		return turnAdoptionUnknown
	}
	return turnAdoptionNone
}

func classifyToolResultAdoption(res *api.ToolResult) turnAdoptionState {
	// Failed calls can still leave durable effects.
	if res.Dispatch != nil ||
		res.OverlayPromotion != nil ||
		res.Verdict != nil ||
		res.FileEditsOmitted > 0 ||
		len(res.FileEdits) > 0 ||
		len(res.FileEditPreviews) > 0 ||
		len(res.PromotionPreviews) > 0 {
		return turnAdoptionAdopted
	}
	if res.Outcome == api.ToolResultOutcomeRejected {
		return turnAdoptionNone
	}
	name := strings.TrimSpace(res.Tool)
	if name == "" {
		return turnAdoptionUnknown
	}
	contract, ok := toolcontract.Lookup(name)
	if !ok {
		return turnAdoptionUnknown
	}
	// A current catalog entry cannot reinterpret a different executed contract.
	if receipt := res.Invocation; receipt != nil &&
		(receipt.Tool != name || receipt.ContractDigest != contract.Digest()) {
		return turnAdoptionUnknown
	}
	if !contract.MutatesWorld() {
		return turnAdoptionNone
	}
	if res.Outcome != api.ToolResultOutcomeCompleted {
		return turnAdoptionUnknown
	}
	return turnAdoptionAdopted
}
