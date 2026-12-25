package questionrelations

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReadRequirements computes requirements rows inside rc.Tx with kind and id
// pushdown. Every guard-backed kind reads its authoritative owner fact and
// returns ErrGuardUnavailable rather than fabricating a met row when an owner
// is missing.
func ReadRequirements(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.RequirementsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	sessionID := rc.sessionID()
	if sessionID == "" {
		return nil, nil
	}
	kindFilter := stringFilter(req, "kind")
	idFilter := stringFilter(req, "id")

	var out []recordrelations.RequirementsRow

	// 1. workers_idle (coordinator only, always present)
	if (kindFilter == "" || kindFilter == "workers_idle") && !rc.isWorker() && rc.canReadKind(recordrelations.CoordinationKind) {
		id := "workers_idle:" + sessionID
		if idFilter == "" || idFilter == id {
			row, err := readWorkersIdleRequirement(ctx, rc, sessionID, id)
			if err != nil {
				return nil, err
			}
			out = append(out, row)
		}
	}

	// 2. scans_settled (coordinator and worker, always present, per-session)
	if (kindFilter == "" || kindFilter == "scans_settled") && rc.canReadKind(recordrelations.SessionKind) {
		id := "scans_settled:" + sessionID
		if idFilter == "" || idFilter == id {
			row, err := readScansSettledRequirement(ctx, rc, sessionID, id)
			if err != nil {
				return nil, err
			}
			out = append(out, row)
		}
	}

	// 3. user_input (coordinator only, always present)
	if (kindFilter == "" || kindFilter == "user_input") && !rc.isWorker() && rc.canReadKind(recordrelations.CoordinationKind) {
		id := "user_input:" + sessionID
		if idFilter == "" || idFilter == id {
			row, err := readUserInputRequirement(ctx, rc, sessionID, id)
			if err != nil {
				return nil, err
			}
			out = append(out, row)
		}
	}

	// 4. decision (coordinator sees all; worker sees own)
	if (kindFilter == "" || kindFilter == "decision") && rc.canReadKind(recordrelations.CoordinationKind) {
		rows, err := readDecisionRequirements(ctx, rc, sessionID, idFilter)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}

	// 5. promotion (coordinator only)
	if (kindFilter == "" || kindFilter == "promotion") && !rc.isWorker() && rc.canReadKind(recordrelations.CoordinationKind) {
		rows, err := readPromotionRequirements(ctx, rc, sessionID, idFilter)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}

	// 6. plan, plan_item and objective (only the coordinator has a plan)
	if !rc.isWorker() && rc.canReadKind(recordrelations.SessionKind) && asksForPlan(sessionID, kindFilter, idFilter) {
		rows, err := readPlanRequirements(ctx, rc, sessionID, kindFilter, idFilter)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}

	return out, nil
}

func readWorkersIdleRequirement(ctx context.Context, rc ReaderContext, sessionID, id string) (recordrelations.RequirementsRow, error) {
	if rc.Guards.WorkerCycleIsIdle == nil {
		return recordrelations.RequirementsRow{}, fmt.Errorf("%w: WorkerCycleIsIdle", ErrGuardUnavailable)
	}
	idle, err := rc.Guards.WorkerCycleIsIdle(ctx, rc.Tx, sessionID)
	if err != nil {
		return recordrelations.RequirementsRow{}, err
	}
	state, reason := string(questionledgers.ReqOpen), "workers_running"
	if idle {
		state, reason = string(questionledgers.ReqMet), "idle"
	}
	return recordrelations.RequirementsRow{
		Id:     id,
		Kind:   "workers_idle",
		State:  state,
		Reason: optString(reason),
	}, nil
}

func readScansSettledRequirement(ctx context.Context, rc ReaderContext, sessionID, id string) (recordrelations.RequirementsRow, error) {
	rows, err := rc.Tx.QueryContext(ctx, `
		SELECT DISTINCT cs.status
		FROM session_scan_bindings ssb
		JOIN code_scans cs ON cs.id = ssb.scan_id
		WHERE ssb.session_id = ?`,
		sessionID,
	)
	if err != nil {
		return recordrelations.RequirementsRow{}, fmt.Errorf("compute scans_settled: %w", err)
	}
	defer func() { _ = rows.Close() }()

	openScans := 0
	for rows.Next() {
		var status string
		if err := rows.Scan(&status); err != nil {
			return recordrelations.RequirementsRow{}, err
		}
		mapped, err := questionledgers.MapScanStatus(api.CodeScanStatus(status))
		if err != nil {
			return recordrelations.RequirementsRow{}, fmt.Errorf("compute scans_settled: %w", err)
		}
		if mapped.State != questionledgers.TaskDone {
			openScans++
		}
	}
	if err := rows.Err(); err != nil {
		return recordrelations.RequirementsRow{}, err
	}
	state, reason := string(questionledgers.ReqMet), "settled"
	if openScans > 0 {
		state, reason = string(questionledgers.ReqOpen), "scans_running"
	}
	return recordrelations.RequirementsRow{
		Id:     id,
		Kind:   "scans_settled",
		State:  state,
		Reason: optString(reason),
	}, nil
}

func readUserInputRequirement(ctx context.Context, rc ReaderContext, sessionID, id string) (recordrelations.RequirementsRow, error) {
	if rc.Guards.HasPendingUserInput == nil {
		return recordrelations.RequirementsRow{}, fmt.Errorf("%w: HasPendingUserInput", ErrGuardUnavailable)
	}
	pending, err := rc.Guards.HasPendingUserInput(ctx, rc.Tx, sessionID)
	if err != nil {
		return recordrelations.RequirementsRow{}, err
	}
	state := string(questionledgers.ReqMet)
	var reason *string
	if pending {
		state = string(questionledgers.ReqOpen)
		reason = optString("pending_input")
	}
	return recordrelations.RequirementsRow{
		Id:      id,
		Kind:    "user_input",
		Subject: optString(sessionID),
		State:   state,
		Reason:  reason,
	}, nil
}

func readDecisionRequirements(ctx context.Context, rc ReaderContext, sessionID, idFilter string) ([]recordrelations.RequirementsRow, error) {
	decisions, err := questionledgers.ListDecisionsTx(ctx, rc.Tx, sessionID, rc.isWorker(), idFilter)
	if err != nil {
		return nil, err
	}
	out := make([]recordrelations.RequirementsRow, 0, len(decisions))
	for _, d := range decisions {
		var state questionledgers.RequirementState
		var reason string
		switch d.LatestState {
		case questionledgers.DecisionAnswered:
			state, reason = questionledgers.ReqMet, "answered"
		case questionledgers.DecisionCleared:
			state, reason = questionledgers.ReqVoid, "cleared"
		case questionledgers.DecisionOpened:
			state, reason = questionledgers.ReqOpen, "awaiting_answer"
		default:
			return nil, fmt.Errorf("decision %s has unknown transition %q", d.DecisionID, d.LatestState)
		}
		out = append(out, recordrelations.RequirementsRow{
			Id:      d.DecisionID,
			Kind:    "decision",
			Subject: optString(d.JobID),
			State:   string(state),
			Reason:  optString(reason),
		})
	}
	return out, nil
}

func readPromotionRequirements(ctx context.Context, rc ReaderContext, sessionID, idFilter string) ([]recordrelations.RequirementsRow, error) {
	results, err := workerrecords.ReadWorkerResultsTx(ctx, rc.Tx, sessionID, false, "")
	if err != nil {
		return nil, err
	}
	var out []recordrelations.RequirementsRow
	for _, r := range results {
		if !r.KeptChanges {
			continue
		}
		state, reason, ok := questionledgers.MapPromotionState(r.MergeStatus, r.ChangeState)
		if !ok {
			continue
		}
		id := "promotion:" + r.ResultID
		if idFilter != "" && idFilter != id {
			continue
		}
		out = append(out, recordrelations.RequirementsRow{
			Id:      id,
			Kind:    "promotion",
			Subject: optString(r.ResultID),
			State:   string(state),
			Reason:  optString(reason),
		})
	}
	return out, nil
}

// ReadDecisionDetails computes decision_details rows inside rc.Tx.
func ReadDecisionDetails(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.DecisionDetailsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	if !rc.canReadKind(recordrelations.CoordinationKind) {
		return nil, nil
	}
	decisions, err := questionledgers.ListDecisionsTx(ctx, rc.Tx, rc.sessionID(), rc.isWorker(), stringFilter(req, "id"))
	if err != nil {
		return nil, err
	}
	out := make([]recordrelations.DecisionDetailsRow, 0, len(decisions))
	for _, d := range decisions {
		out = append(out, recordrelations.DecisionDetailsRow{
			Id:           d.DecisionID,
			Question:     d.Question,
			Options:      optString(d.OptionsJSON),
			BlockerClass: optString(d.BlockerClass),
			ArtifactIds:  optString(d.ArtifactIDsJSON),
			RetryOf:      optString(d.RetryOf),
		})
	}
	return out, nil
}
