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

func (o *OrchestratorImpl) advanceAfterTopologyRecord(ctx context.Context, runID string) error {
	run, err := o.workflows.Topology.TryAutoAdvance(ctx, runID)
	if err != nil {
		var fromPhase string
		var fromRevision int64
		if run != nil {
			fromPhase = strings.TrimSpace(run.CurrentPhase)
			fromRevision = run.Revision
		}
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

func settledWorkerIDs(units []*TopologyUnit) []string {
	ids := make([]string, 0, len(units))
	for _, u := range units {
		if u == nil {
			continue
		}
		wid := strings.TrimSpace(u.WorkerID)
		if wid == "" {
			wid = strings.TrimSpace(u.ID)
		}
		if wid != "" {
			ids = append(ids, wid)
		}
	}
	return ids
}

func (o *OrchestratorImpl) markTopologyPatternComplete(
	ctx context.Context,
	state *runState,
	stage, output string,
	workerIDs []string,
	designForkCriterion string,
) error {
	if o == nil || o.workflows == nil || state == nil {
		return nil
	}
	runID := strings.TrimSpace(state.workflowRunID)
	if runID == "" {
		return nil
	}
	if err := o.workflows.Topology.RecordTopologyStages(ctx, runID, map[string]string{stage: output}, map[string][]string{stage: workerIDs}, designForkCriterion); err != nil {
		return err
	}
	if len(state.stagePhases) > 0 {
		if curPhase := o.workflowPhase(ctx, runID); curPhase != "" && !workflowOwnsPhase(state.stagePhases, curPhase) {
			return nil
		}
	}
	return o.advanceAfterTopologyRecord(ctx, runID)
}
