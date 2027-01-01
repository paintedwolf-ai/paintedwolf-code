package inject

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/workerstate"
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
		changes := addResultActions(occ, w, state)
		if state == string(api.WorkerStateDelivered) && !changes && w["reason"] == string(workerstate.ReasonUnaccounted) {
			occ["delivered_nothing_to_land"] = true
		}
		addInstructable(occ, w, state, changes, ask)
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

// addResultActions records the operations admitted on a worker's latest result
// and reports whether any of them concerns changes.
func addResultActions(occ map[string]any, w map[string]any, state string) bool {
	rawOps, hasOps := w["result_ops"]
	ops, _ := rawOps.([]string)
	if !hasOps && state == string(api.WorkerStateDelivered) {
		ops = []string{"promote", "reject", "shelve"}
	}
	changes := false
	for _, op := range ops {
		switch op {
		case "preview":
		case "promote", "reject", "shelve":
			occ["result_admits_"+op] = true
		default:
			continue
		}
		changes = true
		occ["has_admitted_result_changes"] = true
	}
	return changes
}

// addInstructable names a worker between rounds in each list that an
// instruction to it serves. Ask mode refuses one to a write worker. Only a
// worker with a conversation knows the work it did; a read worker that just
// delivered is listed for corrections alone, because its result is read first.
func addInstructable(occ map[string]any, w map[string]any, state string, changes, ask bool) {
	takes, _ := w["takes_instruction"].(bool)
	reads := w["scope_mode"] == string(api.TaskScopeModeRead)
	if !takes || (ask && !reads) {
		return
	}
	add := func(key string) {
		names, _ := occ[key].([]string)
		name, _ := w["name"].(string)
		occ[key] = append(names, name)
	}
	known, _ := w["has_conversation"].(bool)
	switch api.WorkerState(state) {
	case api.WorkerStateFailed:
		add("failed_workers_to_send_on")
		return
	case api.WorkerStateDelivered:
		if changes {
			add("workers_to_correct_changes")
		} else {
			add("workers_to_correct_findings")
		}
		known = known && !reads
	case api.WorkerStateIdle:
	default:
		return
	}
	switch {
	case known && reads:
		add("read_workers_to_return_to")
	case known:
		add("write_workers_to_return_to")
	}
}
