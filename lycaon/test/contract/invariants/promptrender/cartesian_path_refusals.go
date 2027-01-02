package promptrender

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// pathRefusal is one state in which a place stays closed for a call.
type pathRefusal struct {
	code  policycode.Code
	state string
	tools []string
	data  map[string]any
	// worker limits a state that only a worker's branch can be in.
	worker bool
}

func pathRefusals() []pathRefusal {
	const outside, socket, appFile = "/outside/logs", "/var/run/service.sock", "/state/approvals.yaml"
	return []pathRefusal{
		{code: policycode.SurveyPathEscape, state: "field", tools: []string{"view_image"}, data: map[string]any{"path": outside}},
		{code: policycode.SurveyPathEscape, state: "command asks", tools: []string{"command"}, data: map[string]any{"path": outside, "address_in_command": true, "outside_read_asks": true}},
		{code: policycode.SurveyPathEscape, state: "command cannot ask", tools: []string{"command"}, data: map[string]any{"path": outside, "address_in_command": true, "outside_read_asks": false}, worker: true},
		{code: policycode.SurveyPathEscape, state: "app storage in a field", tools: []string{"view_image", "scan_pack"}, data: map[string]any{"path": ".paintedwolf/recovery", "app_storage": true}},
		{code: policycode.SurveyPathEscape, state: "app storage", tools: []string{"command"}, data: map[string]any{"path": ".paintedwolf/recovery", "address_in_command": true, "app_storage": true}},
		{code: policycode.SandboxControlPlaneDenied, state: "app file, exact read asks", tools: []string{"command"}, data: map[string]any{"path": appFile, "mode": "read", "exact_read_asks": true}},
		{code: policycode.SandboxControlPlaneDenied, state: "app file, read closed", tools: []string{"command", "view_image"}, data: map[string]any{"path": appFile, "mode": "read", "exact_read_asks": false}},
		{code: policycode.SandboxControlPlaneDenied, state: "app file, write", tools: []string{"command"}, data: map[string]any{"path": appFile, "mode": "write", "exact_read_asks": false}},
		{code: policycode.SandboxControlPlaneDenied, state: "app file, read requested", tools: []string{"command"}, data: map[string]any{"path": appFile, "capability": "read_path"}},
		{code: policycode.SandboxControlPlaneDenied, state: "app file, write requested", tools: []string{"command"}, data: map[string]any{"path": appFile, "capability": "write_root"}},
		{code: policycode.GitRepositoryInUse, state: "attached folder", tools: []string{"command", "python"}, data: map[string]any{"path": "/work/app", "repository_user": "/work/app", "repository_user_attached": true}},
		{code: policycode.GitRepositoryInUse, state: "worktree elsewhere", tools: []string{"command", "python"}, data: map[string]any{"path": "/work/library", "repository_user": "/work/library-fix", "repository_user_attached": false}},
		{code: policycode.SandboxSocketPathChanged, state: "socket replaced", tools: []string{"command"}, data: map[string]any{"path": socket}},
		{code: policycode.SandboxSocketPathNotFound, state: "socket missing", tools: []string{"command"}, data: map[string]any{"path": socket}},
	}
}

// runPathRefusals delivers each state to every recipient that can meet it. The
// text names the place, and no recipient is offered what it cannot call.
func runPathRefusals(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	refusals := pathRefusals()
	faults := make([]error, len(cells))
	err := runCellSweeps(ctx, cells, sum, func(ctx context.Context, i int, cell oarproducers.AuthCell, part *CartesianSummary) error {
		for _, refusal := range refusals {
			if refusal.worker && cell.Role != oar.SessionRoleWorker {
				continue
			}
			for _, tool := range refusal.tools {
				if cell.Reach.Status(tool) != toolreach.Callable {
					continue
				}
				obs := h.ObserveRejectedTool(ctx, cell, tool, nil, &toolrejection.ToolReject{Code: refusal.code, Data: refusal.data})
				label := fmt.Sprintf("path/%s/%s/%s/%s", refusal.code, refusal.state, tool, cell.Label)
				if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != refusal.code.String() || !strings.Contains(obs.Body, refusal.data["path"].(string)) {
					faults[i] = errors.Join(faults[i], fmt.Errorf("%s: the refusal does not name the place: %+v", label, obs))
					continue
				}
				part.Violations = append(part.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
			}
		}
		return nil
	})
	return errors.Join(append(faults, err)...)
}
