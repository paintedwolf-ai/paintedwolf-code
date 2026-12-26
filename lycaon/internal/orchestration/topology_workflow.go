package orchestration

import (
	"context"
	"errors"
	"strings"
)

// Topology bind stage names for fan_out, pack, and supervisor workflow phases (bind_topology_stage).
const (
	TopologyBindStageFanOut     = "fan_out"
	TopologyBindStagePack       = "pack"
	TopologyBindStageSupervisor = "supervisor"
)

// advancePhaseError marks an error from the host's post-recording advance
// attempt so OrchestratorImpl.Run leaves the workflow run running (with its
// stage outputs recorded) instead of marking the run permanently failed.
type advancePhaseError struct {
	fromPhase string
	revision  int64
	err       error
}

func (e *advancePhaseError) Error() string { return e.err.Error() }
func (e *advancePhaseError) Unwrap() error { return e.err }

// IsAdvancePhaseError reports whether err came from the host's post-recording
// advance attempt (leaving the run running with its stage outputs recorded).
func IsAdvancePhaseError(err error) bool {
	_, _, ok := AdvancePhaseErrorDetails(err)
	return ok
}

// AdvancePhaseErrorFrom reports whether err came from the host's post-recording
// advance attempt and returns the phase it tried to leave.
func AdvancePhaseErrorFrom(err error) (string, bool) {
	phase, _, ok := AdvancePhaseErrorDetails(err)
	return phase, ok
}

// AdvancePhaseErrorDetails reports whether err came from the host's
// post-recording advance attempt and returns the phase and revision captured at
// the attempt.
func AdvancePhaseErrorDetails(err error) (string, int64, bool) {
	var advanceErr *advancePhaseError
	if !errors.As(err, &advanceErr) {
		return "", 0, false
	}
	return strings.TrimSpace(advanceErr.fromPhase), advanceErr.revision, true
}

func (o *OrchestratorImpl) advanceAfterTopologyRecord(ctx context.Context, runID string, state *runState, stage string) error {
	var fromPhase string
	var fromRevision int64
	if o != nil && o.workflows != nil && strings.TrimSpace(runID) != "" {
		if run, err := o.workflows.Runs.Get(ctx, runID); err == nil && run != nil {
			fromPhase = strings.TrimSpace(run.CurrentPhase)
			fromRevision = run.Revision
		}
	}
	if fromPhase == "" && state != nil && stage != "" {
		if phases := state.stagePhases[stage]; len(phases) == 1 {
			for phase := range phases {
				fromPhase = strings.TrimSpace(phase)
			}
		}
	}
	if _, err := o.workflows.Topology.TryAutoAdvance(ctx, runID); err != nil {
		return &advancePhaseError{fromPhase: fromPhase, revision: fromRevision, err: err}
	}
	return nil
}

func applyWorkflowContextToState(state *runState, wf *workflowRunContext) {
	if state == nil || wf == nil {
		return
	}
	state.workflowRunID = strings.TrimSpace(wf.runID)
	state.workflowID = strings.TrimSpace(wf.id)
	state.workflowVersion = strings.TrimSpace(wf.version)
	state.stagePhases = wf.stagePhases
}

func workflowFieldsFromState(wf *workflowRunContext) (workflowID, workflowVersion, workflowRunID string) {
	if wf == nil {
		return "", "", ""
	}
	return strings.TrimSpace(wf.id), strings.TrimSpace(wf.version), strings.TrimSpace(wf.runID)
}

func (o *OrchestratorImpl) markTopologyPatternComplete(
	ctx context.Context,
	state *runState,
	stage, output, designForkCriterion string,
) error {
	if o == nil || o.workflows == nil || state == nil {
		return nil
	}
	runID := strings.TrimSpace(state.workflowRunID)
	if runID == "" {
		return nil
	}
	if err := o.workflows.Topology.RecordTopologyStages(ctx, runID, map[string]string{stage: output}, nil, designForkCriterion); err != nil {
		return err
	}
	return o.advanceAfterTopologyRecord(ctx, runID, state, stage)
}
