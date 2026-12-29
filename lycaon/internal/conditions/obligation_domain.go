package conditions

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// ObligationGatePrefix identifies obligation gate leaves.
const ObligationGatePrefix = "obligation_settled:"

// ObligationStatusReader reports run-scoped status for the obligation a named
// phase declares, so a phase the run has since left still reads its own terms.
type ObligationStatusReader interface {
	Status(ctx context.Context, workflowRunID, phase string) (api.WorkflowRunObligation, error)
}

// RegisterObligationDomain adds ledger-backed obligation gates.
func RegisterObligationDomain(reg *ConditionRegistry, resolvers map[string]ObligationStatusReader) error {
	if reg == nil {
		return nil
	}
	return reg.RegisterParameterized(ObligationGatePrefix, func(ec EvalContext) (bool, error) {
		kind := strings.TrimSpace(strings.TrimPrefix(ec.ConditionID, ObligationGatePrefix))
		if kind == "" {
			return false, nil
		}
		reader := resolvers[kind]
		if reader == nil {
			return false, nil
		}
		runID := strings.TrimSpace(ec.WorkflowRunID)
		if runID == "" {
			return false, nil
		}
		status, err := reader.Status(ec.Ctx, runID, ec.Phase)
		if err != nil {
			return false, err
		}
		return ObligationSettled(status, ec.Vars, kind), nil
	})
}

// ObligationSettled reports whether a kind's status releases its gate leaf.
func ObligationSettled(status api.WorkflowRunObligation, vars map[string]any, kind string) bool {
	switch status.Status {
	case api.ObligationStatusOff, api.ObligationStatusComplete, api.ObligationStatusFailed:
		return true
	case api.ObligationStatusEmpty:
		// Preserve failures that occur before a ledger row exists.
		return ObligationFailedInVars(vars, kind)
	default:
		return false
	}
}

// ObligationFailedInVars reads the enqueue-failure stamp under obligations.<kind>.
// When both the failure stamp and the current phase_wake carry an entry_id, the
// failure only applies to the matching committed entry.
func ObligationFailedInVars(vars map[string]any, kind string) bool {
	summary := nestedMap(nestedMap(vars, "obligations"), kind)
	if stringVar(summary, "status") != api.ObligationStatusFailed {
		return false
	}
	failEntry := int64Var(summary, "entry_id")
	wakeMap := nestedMap(vars, "phase_wake")
	wakeEntry := int64Var(wakeMap, "obligation_entry_id")
	if wakeEntry <= 0 {
		wakeEntry = int64Var(wakeMap, "entry_id")
	}
	if failEntry > 0 && wakeEntry > 0 && failEntry != wakeEntry {
		return false
	}
	return true
}

func int64Var(m map[string]any, key string) int64 {
	if len(m) == 0 {
		return 0
	}
	switch v := m[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	default:
		return 0
	}
}
