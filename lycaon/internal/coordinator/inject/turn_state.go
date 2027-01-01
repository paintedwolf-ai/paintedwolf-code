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
	// action on a result names the workers whose result admits it.
	vars, err := prompts.Vars(reader, nil)
	if err != nil {
		return "", fmt.Errorf("read the reader's mode: %w", err)
	}
	ask := vars["session_mode"] == string(api.SessionModeAsk)
	for _, w := range in.Workers {
		state, _ := w["state"].(string)
		if state != "" {
			occ["workers_"+state] = true
		}
		changes := addResultActions(occ, w)
		if awaits, _ := w["awaits_acknowledgement"].(bool); awaits && !changes {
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

// addResultActions names a worker in the list of each operation that its latest
// result admits, and reports whether that result has unsettled changes.
func addResultActions(occ map[string]any, w map[string]any) bool {
	ops, _ := w["result_ops"].([]string)
	for _, op := range ops {
		if list, ok := resultActionLists[workerstate.Operation(op)]; ok {
			addName(occ, list, w)
		}
	}
	return slices.Contains(ops, string(workerstate.OpPreview))
}

// resultActionLists are the lists that name workers by what their latest result
// admits. Every result with unsettled changes admits a preview.
var resultActionLists = map[workerstate.Operation]string{
	workerstate.OpPreview: "workers_with_unsettled_changes",
	workerstate.OpPromote: "workers_to_promote",
	workerstate.OpReject:  "workers_to_reject",
	workerstate.OpShelve:  "workers_to_shelve",
}

func addName(occ map[string]any, key string, w map[string]any) {
	names, _ := occ[key].([]string)
	name, _ := w["name"].(string)
	occ[key] = append(names, name)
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
	add := func(key string) { addName(occ, key, w) }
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
