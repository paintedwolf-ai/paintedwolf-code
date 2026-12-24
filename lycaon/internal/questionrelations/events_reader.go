package questionrelations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// ReadEvents reads the reading session's per-session events inside rc.Tx.
// Each effective visibility basis (derived dynamically from EventCatalog and
// the reader's Reach) has its own distinct opaque visible_epoch UUID, so a
// grant narrowing or widening changes events.epoch and never lets an SD21
// cursor confuse sequence numbers across bases. Any pushed epoch equality
// strictly intersects the active visible_epoch.
func ReadEvents(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.EventsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	sessionID := rc.sessionID()
	if sessionID == "" {
		return nil, nil
	}

	activeLedgerEpoch, hasEpoch, err := questionledgers.ActiveEpochTx(ctx, rc.Tx)
	if err != nil {
		return nil, err
	}
	if !hasEpoch {
		return nil, nil
	}

	basisKey, _ := questionledgers.CanonicalBasis(func(pk string) bool {
		return rc.canReadKind(recordrelations.Kind(pk))
	})
	if basisKey == "" {
		return nil, nil
	}
	visEpoch := questionledgers.DeriveVisibilityEpoch(activeLedgerEpoch, sessionID, basisKey)

	if epochFilter := stringFilter(req, "epoch"); epochFilter != "" && epochFilter != visEpoch {
		// Intersect with active visibility epoch: an explicit old or foreign
		// epoch returns no rows and never overrides the active view.
		return nil, nil
	}

	kindFilter := stringFilter(req, "kind")
	allowedKinds, err := allowedEventKinds(rc, kindFilter)
	if err != nil {
		return nil, err
	}
	if len(allowedKinds) == 0 {
		return nil, nil
	}

	// Every catalog-derived visibility basis is materialized at write time in
	// event_log_visibility_epochs / event_log_visible_seq so seq is assigned
	// strictly by the reader's permission basis before any SQL kind filter and
	// never shifts under pruning or restart.
	materializedEpoch, materialized, err := questionledgers.LookupVisibilityBasisTx(ctx, rc.Tx, sessionID, activeLedgerEpoch, basisKey)
	if err != nil {
		return nil, err
	}
	if !materialized {
		return nil, nil
	}
	return readMaterializedEventsTx(ctx, rc.Tx, materializedEpoch, activeLedgerEpoch, allowedKinds)
}

func readMaterializedEventsTx(ctx context.Context, tx *sql.Tx, visEpoch, activeLedgerEpoch string, allowedKinds []string) ([]recordrelations.EventsRow, error) {
	args := make([]any, 0, 2+len(allowedKinds))
	args = append(args, visEpoch, activeLedgerEpoch)
	for _, kind := range allowedKinds {
		args = append(args, kind)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT vs.seq, vs.visible_epoch, e.kind, e.task_id, r.worker_id, r.ordinal, e.requirement_id,
		       e.task_outcome, e.requirement_state, e.reason
		FROM event_log_visible_seq vs
		JOIN event_log e ON e.global_seq = vs.global_seq
		LEFT JOIN worker_rounds r ON r.job_id = e.task_id
		WHERE vs.visible_epoch = ? AND e.epoch = ?
		  AND e.kind IN (`+db.INPlaceholders(len(allowedKinds))+`)
		ORDER BY vs.seq ASC`, args...)
	if err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []recordrelations.EventsRow
	for rows.Next() {
		var seq int64
		var epoch, kind string
		var round sql.NullInt64
		var taskID, workerID, reqID, taskOutcome, reqState, reason sql.NullString
		if err := rows.Scan(&seq, &epoch, &kind, &taskID, &workerID, &round, &reqID, &taskOutcome, &reqState, &reason); err != nil {
			return nil, err
		}
		if _, ok := questionledgers.LookupEventKind(kind); !ok {
			return nil, fmt.Errorf("questionrelations: unknown stored event kind %q", kind)
		}
		out = append(out, recordrelations.EventsRow{
			Seq:              seq,
			Epoch:            epoch,
			Kind:             kind,
			TaskId:           nullStrPtr(taskID),
			WorkerId:         nullStrPtr(workerID),
			Round:            nullInt64Ptr(round),
			RequirementId:    nullStrPtr(reqID),
			TaskOutcome:      nullStrPtr(taskOutcome),
			RequirementState: nullStrPtr(reqState),
			Reason:           nullStrPtr(reason),
		})
	}
	return out, rows.Err()
}

func allowedEventKinds(rc ReaderContext, kindFilter string) ([]string, error) {
	if kindFilter != "" {
		spec, ok := questionledgers.LookupEventKind(kindFilter)
		if !ok {
			return nil, fmt.Errorf("questionrelations: unknown event kind %q", kindFilter)
		}
		if !rc.canReadKind(recordrelations.Kind(spec.PermissionKind)) {
			return nil, nil
		}
		return []string{spec.Kind}, nil
	}
	var allowed []string
	for kind, spec := range questionledgers.EventKindSpecs() {
		if rc.canReadKind(recordrelations.Kind(spec.PermissionKind)) {
			allowed = append(allowed, kind)
		}
	}
	sort.Strings(allowed)
	return allowed, nil
}
