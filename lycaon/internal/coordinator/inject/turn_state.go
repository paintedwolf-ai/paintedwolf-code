package inject

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
)

// TurnStateInjectInput carries variables for inject.turn_state.
type TurnStateInjectInput struct {
	Reader           prompts.Reader
	ProgressSnapshot string
	ProgressMissing  bool
	VerifyRequired   bool
	// Workers is the bounded roster, one map per worker, and WorkersOmitted
	// how many workers it left out.
	Workers        []map[string]any
	WorkersOmitted int
}

// RenderTurnStateBlock renders dynamic turn-state guidance.
func RenderTurnStateBlock(ctx context.Context, renderer *prompts.InjectRenderer, sessionID string, in TurnStateInjectInput) (string, error) {
	if renderer == nil {
		return "", fmt.Errorf("inject renderer not configured")
	}
	reader := in.Reader
	if !reader.Valid() {
		return "", fmt.Errorf("turn-state inject requires a valid reader")
	}
	occ := map[string]any{
		"progress_snapshot": in.ProgressSnapshot,
		"progress_missing":  in.ProgressMissing,
		"verify_required":   in.VerifyRequired,
		"workers":           in.Workers,
		"workers_omitted":   in.WorkersOmitted,
	}
	// Each state present on the roster gates the guidance for it, and each
	// result's admitted operations gate the result-action tools offered.
	ask := reader.Facts()["session_mode"] == string(api.SessionModeAsk)
	for _, w := range in.Workers {
		state, _ := w["state"].(string)
		if state != "" {
			occ["workers_"+state] = true
		}
		addInstructable(occ, w, state, ask)
		if rawOps, hasOps := w["result_ops"]; hasOps {
			ops, _ := rawOps.([]string)
			for _, op := range ops {
				switch op {
				case "preview":
					occ["has_admitted_result_changes"] = true
				case "promote":
					occ["result_admits_promote"] = true
					occ["has_admitted_result_changes"] = true
				case "reject":
					occ["result_admits_reject"] = true
					occ["has_admitted_result_changes"] = true
				case "shelve":
					occ["result_admits_shelve"] = true
					occ["has_admitted_result_changes"] = true
				}
			}
		} else if state == "delivered" {
			occ["result_admits_promote"] = true
			occ["result_admits_reject"] = true
			occ["result_admits_shelve"] = true
			occ["has_admitted_result_changes"] = true
		}
	}
	block, err := anchor.RenderInformWithReader(ctx, anchor.InjectTurnState, anchor.MatchContext{
		Surface:   "coordinator",
		SessionID: sessionID,
	}, renderer, reader, occ)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(block), nil
}

// addInstructable records what an instruction can reach between rounds. Ask
// mode refuses one to a write worker. Only a worker with a conversation knows
// the work it did; a read worker that just delivered is not named, because its
// result is read first.
func addInstructable(occ map[string]any, w map[string]any, state string, ask bool) {
	takes, _ := w["takes_instruction"].(bool)
	reads := w["scope_mode"] == string(api.TaskScopeModeRead)
	if !takes || (ask && !reads) {
		return
	}
	switch api.WorkerState(state) {
	case api.WorkerStateFailed:
		occ["failed_takes_instruction"] = true
		return
	case api.WorkerStateDelivered:
		occ["delivered_takes_instruction"] = true
		if reads {
			return
		}
	case api.WorkerStateIdle:
	default:
		return
	}
	if known, _ := w["has_conversation"].(bool); !known {
		return
	}
	key := "write_workers_to_return_to"
	if reads {
		key = "read_workers_to_return_to"
	}
	names, _ := occ[key].([]string)
	name, _ := w["name"].(string)
	occ[key] = append(names, name)
}
