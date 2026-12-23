package phases

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/toolguard"
	"github.com/lycaon/lycaon/pkg/api"
)

// HostAutoAdvancedFromKey is set when the host auto-advances a workflow phase.
const HostAutoAdvancedFromKey = "host_auto_advanced_from"

// AdvanceToolResult is returned by workflow_advance. On phase_gate_unmet its
// fields mirror the HTTP 409 details body (phase, reason, failed_gate, failed_leaves).
type AdvanceToolResult struct {
	Run             *api.WorkflowRun `json:"run,omitempty"`
	AlreadyAdvanced bool             `json:"already_advanced,omitempty"`
	Error           string           `json:"error,omitempty"`
	FailedLeaves    []string         `json:"failed_leaves,omitempty"`
	FailedGate      string           `json:"failed_gate,omitempty"`
	Reason          string           `json:"reason,omitempty"`
	Phase           string           `json:"phase,omitempty"`
	PendingPhase    string           `json:"pending_phase,omitempty"`
	Message         string           `json:"message,omitempty"`
}

// RegisterAdvanceTool registers workflow_advance for coordinator sessions.
func RegisterAdvanceTool(reg *tools.DefaultRegistry, runs *Service) error {
	if reg == nil || runs == nil {
		return fmt.Errorf("registry and run manager required")
	}
	if err := reg.Register("workflow_advance", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		if !toolguard.IsCoordinatorAgent(tctx.Identity.Agent) {
			return "", fmt.Errorf("workflow_advance requires coordinator role")
		}
		if len(args) > 0 {
			return "", fmt.Errorf("workflow_advance takes no arguments")
		}
		if err := toolguard.RequireSessionProject(ctx, runs.Sessions, tctx); err != nil {
			return "", err
		}
		if replayed, already, ok, replayErr := runs.Journal.ReplayAdvanceOperation(ctx, tctx.Identity.ToolCallID); replayErr != nil || ok {
			if already {
				return marshalAdvanceToolResult(tctx.Effects.Out, alreadyAdvancedResult(replayed, ""))
			}
			return marshalAdvanceToolOutcome(tctx.Effects.Out, replayed, replayErr)
		}
		active, err := runs.Runs.ActiveBySession(ctx, tctx.Identity.SessionID)
		if err != nil {
			return "", err
		}
		if active == nil {
			return "", runstate.ErrNoActiveRun
		}
		vars, err := runs.Runs.GetScaffoldVars(ctx, active.ID)
		if err != nil {
			return "", err
		}
		if inputPending(vars, TransitionRequest{Actor: workflowdef.TransitionActorCoordinator}) {
			return marshalAdvanceToolResult(tctx.Effects.Out, advanceBlockedPendingInput(vars, active.CurrentPhase))
		}
		manifest, err := runs.Resolver.ForRun(ctx, active)
		if err != nil {
			return "", err
		}
		if def, ok := manifest.PhaseByID(active.CurrentPhase); ok {
			if workflowdef.EffectiveAdvancePolicy(manifest, def) != api.AdvanceWhenGateMetCoordinator {
				return marshalAdvanceToolResult(tctx.Effects.Out, AdvanceToolResult{
					Error:   "advance_not_coordinator_mode",
					Phase:   active.CurrentPhase,
					Message: fmt.Sprintf("phase %q uses host auto-advance; workflow_advance is not available on this phase", active.CurrentPhase),
				})
			}
		} else if manifest.Controls.PhaseAdvance.HostOnly() {
			return marshalAdvanceToolResult(tctx.Effects.Out, AdvanceToolResult{
				Error:   "advance_not_coordinator_mode",
				Phase:   active.CurrentPhase,
				Message: fmt.Sprintf("phase %q uses host auto-advance; workflow_advance is not available on this phase", active.CurrentPhase),
			})
		}
		if _, ok := hostAutoAdvancedFromPhase(vars); ok {
			if out, consumed, consumeErr := runs.consumeHostAutoAdvancedMarker(ctx, active.ID, tctx.Identity.ToolCallID); consumeErr != nil {
				return "", consumeErr
			} else if consumed {
				return marshalAdvanceToolResult(tctx.Effects.Out, out)
			}
			// The marker was consumed concurrently; fall through to a real advance
			// against the run's current revision.
			if active, err = runs.Runs.Get(ctx, active.ID); err != nil {
				return "", err
			}
		}
		commandCtx := runstate.WithCommandOperation(runstate.WithExpectedRevision(ctx, active.Revision), tctx.Identity.ToolCallID)
		run, err := runs.advance(withAskRound(commandCtx, tctx.Source.AskMode), active.ID, workflowdef.TransitionActorCoordinator)
		if errors.Is(err, runstate.ErrTransitionPendingInput) {
			// The question arrived after the variables read above.
			if vars, err = runs.Runs.GetScaffoldVars(ctx, active.ID); err != nil {
				return "", err
			}
			return marshalAdvanceToolResult(tctx.Effects.Out, advanceBlockedPendingInput(vars, active.CurrentPhase))
		}
		return marshalAdvanceToolOutcome(tctx.Effects.Out, run, askWorkflowToolError(err, "workflow_advance"))
	}); err != nil {
		return err
	}
	return nil
}

// consumeHostAutoAdvancedMarker clears the host-auto-advanced marker through the command
// journal, so the AlreadyAdvanced receipt replays deterministically for duplicate tool
// calls. consumed is false when a concurrent call took the marker first.
func (m *Service) consumeHostAutoAdvancedMarker(ctx context.Context, runID, toolCallID string) (AdvanceToolResult, bool, error) {
	unlockVars := m.Vars.Lock(runID)
	defer unlockVars()
	run, err := m.Runs.Get(ctx, runID)
	if err != nil {
		return AdvanceToolResult{}, false, err
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, runID)
	if err != nil {
		return AdvanceToolResult{}, false, err
	}
	from, ok := hostAutoAdvancedFromPhase(vars)
	if !ok {
		return AdvanceToolResult{}, false, nil
	}
	commandCtx := runstate.WithCommandOperation(ctx, toolCallID)
	if err := m.Journal.Commit(commandCtx, run, runstate.AdvanceAlreadyCommandKind, struct{}{}, clearHostAutoAdvancedMarker(vars), nil, "", runstate.WorkerMutation{}, nil); err != nil {
		return AdvanceToolResult{}, false, err
	}
	return alreadyAdvancedResult(run, from), true, nil
}

func alreadyAdvancedResult(run *api.WorkflowRun, fromPhase string) AdvanceToolResult {
	result := AdvanceToolResult{
		Run:             run,
		AlreadyAdvanced: true,
		Message:         "host already advanced this phase",
	}
	if run != nil {
		result.Phase = run.CurrentPhase
	}
	if fromPhase != "" {
		result.Message = fmt.Sprintf("host already advanced from phase %q", fromPhase)
	}
	return result
}

func marshalAdvanceToolOutcome(out *tools.ToolInvocationOut, run *api.WorkflowRun, err error) (string, error) {
	if err == nil {
		return marshalAdvanceToolResult(out, AdvanceToolResult{Run: run})
	}
	if gateErr, ok := runstate.IsPhaseGateUnmet(err); ok {
		return marshalAdvanceToolResult(out, AdvanceToolResult{
			Error: "phase_gate_unmet", Phase: gateErr.Phase, Reason: gateErr.Reason,
			FailedGate: gateErr.FailedGate, FailedLeaves: append([]string(nil), gateErr.FailedLeaves...),
			Message: gateErr.Error(),
		})
	}
	return "", err
}

func marshalAdvanceToolResult(out *tools.ToolInvocationOut, result AdvanceToolResult) (string, error) {
	publishAdvanceToolOutcome(out, result)
	raw, err := json.Marshal(result)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func publishAdvanceToolOutcome(out *tools.ToolInvocationOut, result AdvanceToolResult) {
	if out == nil {
		return
	}
	phase := strings.TrimSpace(result.Phase)
	switch result.Error {
	case "phase_gate_unmet":
		out.Facts = out.Facts.WithFeedback(policycode.WorkflowGateBlocked, map[string]any{
			"phase": phase, "reason": result.Reason, "failed_gate": result.FailedGate,
			"blocked": strings.Join(result.FailedLeaves, ","),
		}, nil)
		out.Completion = &api.ToolCompletion{Operation: "workflow_advance", State: "blocked"}
	case "advance_not_coordinator_mode":
		out.Facts = out.Facts.WithFeedback(policycode.WorkflowAdvanceNotCoordinatorMode, map[string]any{"phase": phase}, nil)
		out.Completion = &api.ToolCompletion{Operation: "workflow_advance", State: "unavailable"}
	case "pending_user_input":
		out.Completion = &api.ToolCompletion{Operation: "workflow_advance", State: "pending_input"}
	case "":
		if result.Run != nil {
			out.Completion = &api.ToolCompletion{Operation: "workflow_advance", State: "advanced", ResourceKind: "workflow_run", ResourceID: strings.TrimSpace(result.Run.ID)}
		}
	default:
		out.Completion = &api.ToolCompletion{Operation: "workflow_advance", State: "failed"}
	}
}

func advanceBlockedPendingInput(vars map[string]any, currentPhase string) AdvanceToolResult {
	result := AdvanceToolResult{
		Error:   "pending_user_input",
		Phase:   currentPhase,
		Message: "advance blocked while user feedback or a decision is pending",
	}
	if phase, ok := runstate.PendingFeedbackPhase(vars); ok {
		result.PendingPhase = phase
		result.Message = fmt.Sprintf("advance blocked: pending user feedback on phase %q", phase)
	}
	return result
}

func hostAutoAdvancedFromPhase(vars map[string]any) (string, bool) {
	if vars == nil {
		return "", false
	}
	raw, ok := vars[HostAutoAdvancedFromKey]
	if !ok {
		return "", false
	}
	phase, _ := raw.(string)
	phase = strings.TrimSpace(phase)
	if phase == "" {
		return "", false
	}
	return phase, true
}

func clearHostAutoAdvancedMarker(vars map[string]any) map[string]any {
	vars = runstate.CloneVars(vars)
	delete(vars, HostAutoAdvancedFromKey)
	return vars
}

func stampHostAutoAdvancedFrom(vars map[string]any, fromPhase string) map[string]any {
	fromPhase = strings.TrimSpace(fromPhase)
	if fromPhase == "" {
		return vars
	}
	return runstate.SetHostVar(vars, HostAutoAdvancedFromKey, fromPhase)
}
