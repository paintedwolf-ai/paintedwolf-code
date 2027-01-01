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
func ReadRequirements(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.RequirementsRow, []recordrelations.Incomplete, error) {
	if rc.Tx == nil {
		return nil, nil, errors.New("questionrelations: read transaction required")
	}
	sessionID := rc.sessionID()
	if sessionID == "" {
		return nil, nil, nil
	}
	idFilter := stringFilter(req, "id")
	shown, withheld := rc.wantedKinds(requirementKinds, stringFilter(req, "kind"))

	var out []recordrelations.RequirementsRow
	// Each of these is one row that is always there.
	for _, single := range []struct {
		kind string
		read func(context.Context, ReaderContext, string, string) (recordrelations.RequirementsRow, error)
	}{
		{"workers_idle", readWorkersIdleRequirement},
		{"scans_settled", readScansSettledRequirement},
		{"user_input", readUserInputRequirement},
	} {
		id := single.kind + ":" + sessionID
		if !shown[single.kind] || (idFilter != "" && idFilter != id) {
			continue
		}
		row, err := single.read(ctx, rc, sessionID, id)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, row)
	}
	if shown["decision"] {
		rows, err := readDecisionRequirements(ctx, rc, sessionID, idFilter)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, rows...)
	}
	var unreadable []recordrelations.Incomplete
	if shown["promotion"] {
		rows, gaps, err := readPromotionRequirements(ctx, rc, sessionID, idFilter)
		if err != nil {
			return nil, nil, err
		}
		out, unreadable = append(out, rows...), gaps
	}
	if kinds := shownPlanKinds(shown); len(kinds) > 0 && asksForPlan(sessionID, idFilter) {
		rows, err := readPlanRequirements(ctx, rc, sessionID, kinds, idFilter)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, rows...)
	}
	return out, gapsOfRead(withheld, unreadable, idFilter, len(out)), nil
}

func readWorkersIdleRequirement(ctx context.Context, rc ReaderContext, sessionID, id string) (recordrelations.RequirementsRow, error) {
	if rc.Guards.WorkerCycleIsIdle == nil {
		return recordrelations.RequirementsRow{}, fmt.Errorf("%w: WorkerCycleIsIdle", ErrGuardUnavailable)
	}
	idle, err := rc.Guards.WorkerCycleIsIdle(ctx, rc.Tx, sessionID)
	undecided := errors.Is(err, ErrGuardUndecided)
	if err != nil && !undecided {
		return recordrelations.RequirementsRow{}, err
	}
	state, reason := string(questionledgers.ReqOpen), "workers_running"
	if undecided {
		state, reason = string(questionledgers.ReqUnknown), "worker_needs_recovery"
	}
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

func readPromotionRequirements(ctx context.Context, rc ReaderContext, sessionID, idFilter string) ([]recordrelations.RequirementsRow, []recordrelations.Incomplete, error) {
	results, err := workerrecords.ReadWorkerResultsTx(ctx, rc.Tx, sessionID, false, "")
	if err != nil {
		return nil, nil, err
	}
	var out []recordrelations.RequirementsRow
	var unreadable []recordrelations.Incomplete
	for _, r := range results {
		id := "promotion:" + r.ResultID
		if !r.KeptChanges || (idFilter != "" && idFilter != id) {
			continue
		}
		state, reason, err := questionledgers.MapPromotionState(r.MergeStatus, r.ChangeState)
		if err != nil {
			unreadable = append(unreadable, unreadableRecord(id))
			continue
		}
		if state == "" {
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
	return out, unreadable, nil
}

// ReadDecisionDetails computes decision_details rows inside rc.Tx.
func ReadDecisionDetails(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.DecisionDetailsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	if !rc.Reach.AllowedKind(recordrelations.CoordinationKind) {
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
