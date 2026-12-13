package turnguards

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// ParentReader exposes DC01's parent-scoped worker reading when backed by
// *workeroutcomes.State.
type ParentReader interface {
	ReadParent(context.Context, *api.Session) (workeroutcomes.ParentReading, error)
}

// CheckReportEligibility evaluates the shared assignment report eligibility
// decision and returns the compact versioned disposition for promptloop
// revalidation and turn settlement (DC03).
func (m *Service) CheckReportEligibility(
	ctx context.Context,
	sess *api.Session,
	history []api.Message,
	surfaceID string,
	turnTools []string,
	invokeAllowed bool,
) *promptresult.EligibilityDisposition {
	if m == nil || sess == nil {
		return nil
	}
	decision, _, _ := m.evaluateFinishEligibility(ctx, sess, history, surfaceID, true, false, turnTools, invokeAllowed)
	return decision.Disposition()
}

// EvaluateReportEligibility computes the shared assignment report eligibility
// decision from DC01's ParentReading, current scoped progress, surface
// declaration, and typed turn ownership.
func (m *Service) EvaluateReportEligibility(
	ctx context.Context,
	sess *api.Session,
	history []api.Message,
	surfaceID string,
	turnTools []string,
	invokeAllowed bool,
) workeroutcomes.ReportEligibilityDecision {
	decision, _, _ := m.evaluateFinishEligibility(ctx, sess, history, surfaceID, true, false, turnTools, invokeAllowed)
	return decision
}

func (m *Service) evaluateFinishEligibility(
	ctx context.Context,
	sess *api.Session,
	history []api.Message,
	surfaceID string,
	callerWorkersIdle bool,
	hasCallerWorkersIdle bool,
	turnTools []string,
	invokeAllowed bool,
) (workeroutcomes.ReportEligibilityDecision, surface.ImplementSessionState, progress.Snapshot) {
	if m == nil || sess == nil {
		return workeroutcomes.ReportEligibilityDecision{
			Status:   promptresult.EligibilityStatusExempt,
			Eligible: true,
		}, surface.ImplementSessionState{}, progress.Snapshot{}
	}

	var implState surface.ImplementSessionState
	if m.state != nil {
		implState = m.state.ForSession(ctx, sess)
	}
	root := sessiontree.RootID(ctx, m.store, sess.ID)
	var snap progress.Snapshot
	progressReadFailed := false
	if m.progress != nil {
		if s, err := m.progress.Snapshot(ctx, root); err != nil {
			progressReadFailed = true
		} else {
			snap = s
		}
	}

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
	hasInputs := false
	if reader, ok := m.state.(ParentReader); ok {
		reading, err := reader.ReadParent(ctx, sess)
		if err != nil {
			unknownErr, ok := workeroutcomes.IsReadUnknown(err)
			if !ok {
				unknownErr = &workeroutcomes.ReadUnknownError{
					Kind:      workeroutcomes.ReadUnknownReadFailed,
					ProjectID: sess.ProjectID,
					SessionID: sess.ID,
					Err:       err,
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
			inputs = reading.EligibilityInputs(progressVersion, runID, intentID)
		}
		hasInputs = true
	}

	if !hasInputs && hasCallerWorkersIdle && !callerWorkersIdle && implState.WorkersInFlight == 0 {
		implState.WorkersInFlight = 1
	}

	hostCycleTurn := surface.HostCycleTurn(history)
	surfaceMayFinish := guard.SurfaceFinishesWithUserProse(surfaceID)
	directSideReply := !hostCycleTurn &&
		!isUserContinuationTurn(history) &&
		hasPriorUserIntent(history) &&
		!turnAdoptedAssignment(history, turnTools) &&
		surfaceMayFinish

	req := workeroutcomes.ReportEligibilityRequest{
		Inputs:              inputs,
		HasInputs:           hasInputs,
		Progress:            snap,
		ProgressReadFailed:  progressReadFailed,
		SurfaceID:           strings.TrimSpace(surfaceID),
		SurfaceMayFinish:    surfaceMayFinish,
		HostCycleTurn:       hostCycleTurn,
		BatchClosed:         false, // BatchClosed is enforced by COORDINATOR_BATCH_ALREADY_CLOSED.
		DirectUserSideReply: directSideReply,
		WorkerChild:         sess.IsWorkerChild(),
		AskMode:             sess.Mode == api.SessionModeAsk,
		PendingUserInput:    implState.PendingUserInput,
		ForcedCloseout:      !invokeAllowed,
		LegacyState:         &implState,
		History:             history,
	}
	decision := workeroutcomes.EvaluateReportEligibility(req)
	return decision, implState, snap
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

// turnAdoptedAssignment reports whether the current turn (since the latest
// visible user intent boundary) actually completed an assignment-mutating tool
// action. A rejected tool call does not count as adoption.
func turnAdoptedAssignment(history []api.Message, turnTools []string) bool {
	since := api.UserIntentBoundary(history)
	sawToolResults := false
	for i := since; i < len(history); i++ {
		msg := history[i]
		if msg.Role != api.MessageRoleTool || msg.ToolResult == nil {
			continue
		}
		sawToolResults = true
		if msg.ToolResult.Outcome != api.ToolResultOutcomeCompleted {
			continue
		}
		if isAssignmentMutatingTool(msg.ToolResult.Tool) {
			return true
		}
	}
	// When no tool results appear in history (unit tests passing turnTools only),
	// fall back to checking turnTools.
	if !sawToolResults {
		for _, name := range turnTools {
			if isAssignmentMutatingTool(name) {
				return true
			}
		}
	}
	return false
}

func isAssignmentMutatingTool(name string) bool {
	switch strings.TrimSpace(name) {
	case "update_progress",
		"task",
		"instruct_worker",
		"worker_cancel",
		"answer_decision",
		"promote_overlay",
		"reject_overlay",
		"shelve_overlay",
		"edit",
		"write",
		"verify":
		return true
	}
	return false
}
