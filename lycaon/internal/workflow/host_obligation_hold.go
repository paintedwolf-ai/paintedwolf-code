package workflow

import (
	"context"
	"sort"
	"strings"

	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// HostObligationHold parks coordinator turns until host-observed work settles.
type HostObligationHold struct {
	Kind string
}

// HoldsForRun returns run's unsettled host obligations.
// Callers leave turns enabled on read errors so the session can report failures.
func (m *Obligations) HoldsForRun(ctx context.Context, run *api.WorkflowRun) ([]HostObligationHold, error) {
	if m == nil || run == nil || run.Status != api.WorkflowRunStatusRunning {
		return nil, nil
	}
	checks, err := m.Phases.ObligationChecks(ctx, run)
	if err != nil {
		return nil, err
	}
	var holds []HostObligationHold
	for _, check := range checks {
		if check.State == workflowphases.CheckMet {
			continue
		}
		if check.Subject != workflowphases.TopologyObligation && m.Kinds[check.Subject] == nil {
			// Phase entry reports unregistered kinds; parking would hide the error.
			continue
		}
		if check.Reason == workflowphases.ReasonEvaluationFailed {
			return nil, check.Refusal()
		}
		holds = append(holds, HostObligationHold{Kind: check.Subject})
	}
	sort.Slice(holds, func(i, j int) bool { return holds[i].Kind < holds[j].Kind })
	return holds, nil
}

func (m *Obligations) sessionHolds(ctx context.Context, sessionID string) ([]HostObligationHold, error) {
	if m == nil || m.Runs == nil {
		return nil, nil
	}
	run, err := m.Runs.ActiveBySession(ctx, strings.TrimSpace(sessionID))
	if err != nil || run == nil {
		return nil, err
	}
	return m.HoldsForRun(ctx, run)
}

// HostObligationHeldForRun reports whether a host observer holds run's current phase.
func (m *Obligations) HostObligationHeldForRun(ctx context.Context, run *api.WorkflowRun) (bool, error) {
	holds, err := m.HoldsForRun(ctx, run)
	return len(holds) > 0, runstate.Unread("host obligations of phase", err)
}

// HostObligationHeld reports whether a host observer holds the current phase.
func (m *Obligations) HostObligationHeld(ctx context.Context, sessionID string) (bool, error) {
	holds, err := m.sessionHolds(ctx, sessionID)
	return len(holds) > 0, runstate.Unread("host obligations of phase", err)
}

// HostObligationHoldKinds names the holding kinds for park reasons and copy.
func (m *Obligations) HostObligationHoldKinds(ctx context.Context, sessionID string) []string {
	holds, err := m.sessionHolds(ctx, sessionID)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(holds))
	for _, hold := range holds {
		out = append(out, hold.Kind)
	}
	return out
}
