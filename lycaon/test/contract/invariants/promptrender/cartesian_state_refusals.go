package promptrender

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// stateRefusal is one state of a refusal whose text follows from facts of the case.
type stateRefusal struct {
	code  policycode.Code
	state string
	tool  string
	data  map[string]any
	// names are the values of this case that the text must show.
	names []string
	// role limits a state to the one that can meet it; empty means both.
	role string
}

func stateRefusals() []stateRefusal {
	return []stateRefusal{
		{code: policycode.PolicyContextChanged, state: "folder entered", tool: "command", data: map[string]any{"path": "src/one.go"}},
		{code: policycode.PolicyContextChanged, state: "too many folders", tool: "command", data: map[string]any{"path": "src/one.go", "reason": "scope_limit", "count": 70, "limit": 64}, names: []string{"70", "64"}},
		{code: policycode.SubmitVerdictReviewRequired, state: "not started", tool: "command", role: "coordinator", data: map[string]any{"reason": "review_not_started", "workflow_work_id": "review/skeptic", "agent_type": "skeptic"}, names: []string{"review/skeptic"}},
		{code: policycode.SubmitVerdictReviewRequired, state: "running", tool: "command", role: "coordinator", data: map[string]any{"reason": "review_running", "workflow_work_id": "question/c1"}, names: []string{"question/c1"}},
		{code: policycode.WorkerTypeUnavailable, state: "others can start", tool: "command", role: "coordinator", data: map[string]any{"agent_type": "gone", "workflow_allowed_agents": []string{"repo-researcher"}}, names: []string{"gone", "repo-researcher"}},
		{code: policycode.WorkerTypeUnavailable, state: "none can start", tool: "command", role: "coordinator", data: map[string]any{"agent_type": "gone"}, names: []string{"gone"}},
		{code: policycode.WorkerWorkspaceRequired, state: "one runs without a folder", tool: "command", role: "coordinator", data: map[string]any{"agent_type": "implementer", "workflow_allowed_agents": []string{"web-researcher"}}, names: []string{"implementer", "web-researcher"}},
		{code: policycode.WorkerWorkspaceRequired, state: "none runs without a folder", tool: "command", role: "coordinator", data: map[string]any{"agent_type": "implementer"}, names: []string{"implementer"}},
		{code: policycode.CoordinatorReadOutsideScope, state: "limited step", tool: "command", role: "coordinator", data: map[string]any{"path": "src/one.go", "patterns_list": "- `docs/**`"}, names: []string{"src/one.go", "docs/**"}},
		{code: policycode.CoordinatorReadOutsideScope, state: "recovery data", tool: "command", role: "coordinator", data: map[string]any{"path": "notes/.recovery/a", "patterns_list": "", "reason": "recovery_data"}, names: []string{"notes/.recovery/a"}},
		{code: policycode.CoordinatorReadOutsideScope, state: "no readable patterns", tool: "command", role: "coordinator", data: map[string]any{"path": "src/one.go", "patterns_list": ""}, names: []string{"src/one.go"}},
		{code: policycode.CwdScratchNotVerification, state: "scratch", tool: "command", data: map[string]any{"cwd": "$scratch/a"}, names: []string{"$scratch/a"}},
		{code: policycode.ToolResultTooLarge, state: "pages left out", tool: "command", data: map[string]any{"bytes": 900, "cap": 100, "execution_outcome": "completed", "reason": "unpaginated_survey", "unpaginated_survey": true, "missing_args": "offset"}, names: []string{"900", "100", "offset"}},
		{code: policycode.ToolResultTooLarge, state: "structured", tool: "command", data: map[string]any{"bytes": 900, "cap": 100, "execution_outcome": "completed", "reason": "structured_spill_cap"}, names: []string{"900", "100"}},
		{code: policycode.ToolResultTooLarge, state: "text", tool: "command", data: map[string]any{"bytes": 900, "cap": 100, "execution_outcome": "completed", "reason": "opaque_overflow", "opaque_overflow": true}, names: []string{"900", "100"}},
		{code: policycode.AskUserCompareArity, state: "no artifacts", tool: "command", role: "coordinator", data: map[string]any{"reason": "no_artifacts", "ask_artifact_count": 0, "ask_artifact_limit": 4}, names: []string{"0", "4", "leave `purpose` out"}},
		{code: policycode.AskUserCompareArity, state: "one artifact", tool: "command", role: "coordinator", data: map[string]any{"reason": "one_artifact", "ask_artifact_count": 1, "ask_artifact_limit": 4}, names: []string{"1", "4", "leave `purpose` out for review"}},
		{code: policycode.AskUserCompareArity, state: "too many artifacts", tool: "command", role: "coordinator", data: map[string]any{"reason": "too_many_artifacts", "ask_artifact_count": 5, "ask_artifact_limit": 4}, names: []string{"5", "4"}},
		{code: policycode.AskUserPurposeInvalid, state: "no artifacts", tool: "command", role: "coordinator", data: map[string]any{"reason": "no_artifacts", "ask_purpose": "default", "ask_purposes": []string{"clarify", "review", "compare"}, "ask_artifact_count": 0}, names: []string{"default", "0", "leave `purpose` out"}},
		{code: policycode.AskUserPurposeInvalid, state: "one artifact", tool: "command", role: "coordinator", data: map[string]any{"reason": "one_artifact", "ask_purpose": "clarify", "ask_purposes": []string{"clarify", "review", "compare"}, "ask_artifact_count": 1}, names: []string{"clarify", "1", "leave `purpose` out for review"}},
		{code: policycode.AskUserPurposeInvalid, state: "several artifacts", tool: "command", role: "coordinator", data: map[string]any{"reason": "several_artifacts", "ask_purpose": "clarify", "ask_purposes": []string{"clarify", "review", "compare"}, "ask_artifact_count": 2}, names: []string{"clarify", "2", "compare"}},
	}
}

// runStateRefusals delivers each state to every recipient that can meet it. No
// two states of one code read the same, and each names what it is about.
func runStateRefusals(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	refusals := stateRefusals()
	faults := make([]error, len(cells))
	err := runCellSweeps(ctx, cells, sum, func(ctx context.Context, i int, cell oarproducers.AuthCell, part *CartesianSummary) error {
		bodies := map[string]string{}
		for _, refusal := range refusals {
			if refusal.role != "" && cell.Role != refusal.role || cell.Reach.Status(refusal.tool) != toolreach.Callable {
				continue
			}
			label := fmt.Sprintf("state/%s/%s/%s", refusal.code, refusal.state, cell.Label)
			obs := h.ObserveRejectedTool(ctx, cell, refusal.tool, nil, &toolrejection.ToolReject{Code: refusal.code, Data: refusal.data})
			if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != refusal.code.String() || obs.Body == "" {
				faults[i] = errors.Join(faults[i], fmt.Errorf("%s: the refusal lost its text: %+v", label, obs))
				continue
			}
			for _, name := range refusal.names {
				if !strings.Contains(obs.Body, name) {
					faults[i] = errors.Join(faults[i], fmt.Errorf("%s: the refusal does not name %q: %s", label, name, obs.Body))
				}
			}
			if other, same := bodies[obs.Body]; same {
				faults[i] = errors.Join(faults[i], fmt.Errorf("%s: reads the same as %s: %s", label, other, obs.Body))
			}
			bodies[obs.Body] = refusal.state
			part.Violations = append(part.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
		}
		return nil
	})
	return errors.Join(append(faults, err)...)
}
