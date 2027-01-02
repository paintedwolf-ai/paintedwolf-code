package inject

import (
	"context"
	"fmt"
	"slices"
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
	// OpenPlanItem is the ID of the first pending item of the plan, or 0.
	OpenPlanItem    uint64
	ProgressMissing bool
	VerifyRequired  bool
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
		"open_plan_item":    int(in.OpenPlanItem), //nolint:gosec // G115 — the store counts in int64.
		"progress_missing":  in.ProgressMissing,
		"verify_required":   in.VerifyRequired,
		"workers":           in.Workers,
		"workers_omitted":   in.WorkersOmitted,
	}
	// Each state present on the roster gates the guidance for it, and each
	// action on a result names the results that admit it.
	ask := reader.AskMode()
	var unacknowledged []string
	for _, w := range in.Workers {
		state, _ := w["state"].(string)
		if state != "" {
			occ["workers_"+state] = true
		}
		changes := addResultActions(occ, w)
		if awaits, _ := w["awaits_acknowledgement"].(bool); awaits {
			if handle, _ := w["result_handle"].(string); handle != "" {
				unacknowledged = append(unacknowledged, handle)
			}
			if !changes {
				occ["delivered_nothing_to_land"] = true
			}
		}
		addInstructable(occ, w, state, changes, ask)
	}
	if len(unacknowledged) == 1 && in.WorkersOmitted == 0 {
		occ["acknowledge_handle"] = unacknowledged[0]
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

// addResultActions adds the ID of a worker's latest result to the list of each
// operation that it admits on its changes, and reports whether it has unsettled
// changes: every such result admits a preview.
func addResultActions(occ map[string]any, w map[string]any) bool {
	ops, _ := w["result_ops"].([]string)
	for _, op := range workerstate.ChangeOps() {
		if slices.Contains(ops, string(op)) {
			addValue(occ, "results_to_"+string(op), w["result_handle"])
		}
	}
	return slices.Contains(ops, string(workerstate.OpPreview))
}

func addValue(occ map[string]any, key string, value any) {
	values, _ := occ[key].([]string)
	text, _ := value.(string)
	occ[key] = append(values, text)
}

// addInstructable names a worker in each list that an instruction to it serves.
// Ask mode refuses one to a write worker. Only a worker with a conversation
// knows the work it did; a read worker that just delivered is listed for
// corrections alone, because its result is read first.
func addInstructable(occ map[string]any, w map[string]any, state string, changes, ask bool) {
	takes, _ := w["takes_instruction"].(bool)
	reads := w["scope_mode"] == string(api.TaskScopeModeRead)
	if !takes || (ask && !reads) {
		return
	}
	add := func(key string) { addValue(occ, key, w["name"]) }
	known, _ := w["has_conversation"].(bool)
	switch api.WorkerState(state) {
	case api.WorkerStateWorking:
		add("working_workers_to_redirect")
		return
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
	case api.WorkerStatePlanned, api.WorkerStateWaiting,
		api.WorkerStateAsking, api.WorkerStateRecovering, api.WorkerStateClosed:
		return
	}
	switch {
	case known && reads:
		add("read_workers_to_return_to")
	case known:
		add("write_workers_to_return_to")
	}
}
