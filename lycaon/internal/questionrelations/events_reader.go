package questionrelations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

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

	// If this visibility basis is materialized in event_log_visibility_epochs,
	// read directly from event_log_visible_seq so seq values survive pruning.
	materializedEpoch, materialized, err := questionledgers.LookupVisibilityBasisTx(ctx, rc.Tx, sessionID, activeLedgerEpoch, basisKey)
	if err != nil {
		return nil, err
	}
	if materialized {
		return readMaterializedEventsTx(ctx, rc.Tx, materializedEpoch, activeLedgerEpoch, allowedKinds)
	}
	return readProjectedEventsTx(ctx, rc.Tx, sessionID, activeLedgerEpoch, visEpoch, allowedKinds, kindFilter)
}

func readMaterializedEventsTx(ctx context.Context, tx *sql.Tx, visEpoch, activeLedgerEpoch string, allowedKinds []string) ([]recordrelations.EventsRow, error) {
	placeholders := make([]string, len(allowedKinds))
	args := make([]any, 0, 2+len(allowedKinds))
	args = append(args, visEpoch, activeLedgerEpoch)
	for i, k := range allowedKinds {
		placeholders[i] = "?"
		args = append(args, k)
	}

	query := fmt.Sprintf(`
		SELECT vs.seq, vs.visible_epoch, e.kind, e.task_id, e.requirement_id,
		       e.task_outcome, e.requirement_state, e.reason
		FROM event_log_visible_seq vs
		JOIN event_log e ON e.global_seq = vs.global_seq
		WHERE vs.visible_epoch = ? AND e.epoch = ?
		  AND e.kind IN (%s)
		ORDER BY vs.seq ASC`, strings.Join(placeholders, ", "))

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []recordrelations.EventsRow
	for rows.Next() {
		var seq int64
		var epoch, kind string
		var taskID, reqID, taskOutcome, reqState, reason sql.NullString
		if err := rows.Scan(&seq, &epoch, &kind, &taskID, &reqID, &taskOutcome, &reqState, &reason); err != nil {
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
			RequirementId:    nullStrPtr(reqID),
			TaskOutcome:      nullStrPtr(taskOutcome),
			RequirementState: nullStrPtr(reqState),
			Reason:           nullStrPtr(reason),
		})
	}
	return out, rows.Err()
}

// readProjectedEventsTx serves a read-only transaction whose visibility basis
// has not yet been materialized in event_log_visibility_epochs, assigning
// gap-free seq across all basis-permitted events in global_seq order and then
// applying any ordinary kind filter without renumbering.
func readProjectedEventsTx(ctx context.Context, tx *sql.Tx, sessionID, activeLedgerEpoch, visEpoch string, allowedKinds []string, kindFilter string) ([]recordrelations.EventsRow, error) {
	allowedSet := make(map[string]bool, len(allowedKinds))
	for _, k := range allowedKinds {
		allowedSet[k] = true
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT e.kind, e.task_id, e.requirement_id,
		       e.task_outcome, e.requirement_state, e.reason
		FROM event_log_audience a
		JOIN event_log e ON e.global_seq = a.global_seq
		WHERE a.session_id = ? AND e.epoch = ?
		ORDER BY e.global_seq ASC`,
		sessionID, activeLedgerEpoch,
	)
	if err != nil {
		return nil, fmt.Errorf("project events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []recordrelations.EventsRow
	var seq int64
	for rows.Next() {
		var kind string
		var taskID, reqID, taskOutcome, reqState, reason sql.NullString
		if err := rows.Scan(&kind, &taskID, &reqID, &taskOutcome, &reqState, &reason); err != nil {
			return nil, err
		}
		if _, ok := questionledgers.LookupEventKind(kind); !ok {
			return nil, fmt.Errorf("questionrelations: unknown stored event kind %q", kind)
		}
		if !allowedSet[kind] && kindFilter == "" {
			continue
		}
		// Advance basis seq for every event permitted by the reader's basis,
		// regardless of an ordinary WHERE kind = ? filter.
		if kindFilter == "" || allowedSet[kind] {
			seq++
			if kindFilter != "" && kind != kindFilter {
				continue
			}
			out = append(out, recordrelations.EventsRow{
				Seq:              seq,
				Epoch:            visEpoch,
				Kind:             kind,
				TaskId:           nullStrPtr(taskID),
				RequirementId:    nullStrPtr(reqID),
				TaskOutcome:      nullStrPtr(taskOutcome),
				RequirementState: nullStrPtr(reqState),
				Reason:           nullStrPtr(reason),
			})
		}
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
	for kind, spec := range questionledgers.EventCatalog {
		if rc.canReadKind(recordrelations.Kind(spec.PermissionKind)) {
			allowed = append(allowed, kind)
		}
	}
	sort.Strings(allowed)
	return allowed, nil
}
