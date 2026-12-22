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

// ReadEvents reads the reading session's per-session events from event_log
// inside rc.Tx, strictly scoped to the active epoch (unless an explicit epoch
// filter is pushed down), refusing unknown kinds, and filtering by catalog
// permission kinds before projecting rows.
func ReadEvents(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.EventsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	sessionID := rc.sessionID()
	if sessionID == "" {
		return nil, nil
	}

	activeEpoch, hasEpoch, err := questionledgers.ActiveEpochTx(ctx, rc.Tx)
	if err != nil {
		return nil, err
	}
	if !hasEpoch {
		return nil, nil
	}
	epochFilter := stringFilter(req, "epoch")
	if epochFilter == "" {
		epochFilter = activeEpoch
	}

	kindFilter := stringFilter(req, "kind")
	allowedKinds, err := allowedEventKinds(rc, kindFilter)
	if err != nil {
		return nil, err
	}
	if len(allowedKinds) == 0 {
		return nil, nil
	}

	placeholders := make([]string, len(allowedKinds))
	args := make([]any, 0, 3+len(allowedKinds))
	args = append(args, sessionID, epochFilter, epochFilter)
	for i, k := range allowedKinds {
		placeholders[i] = "?"
		args = append(args, k)
	}

	query := fmt.Sprintf(`
		SELECT s.seq, s.epoch, e.kind, e.task_id, e.requirement_id,
		       e.task_outcome, e.requirement_state, e.reason
		FROM event_log_session_seq s
		JOIN event_log e ON e.global_seq = s.global_seq
		WHERE s.session_id = ? AND s.epoch = ? AND e.epoch = ?
		  AND e.kind IN (%s)
		ORDER BY s.seq ASC`, strings.Join(placeholders, ", "))

	rows, err := rc.Tx.QueryContext(ctx, query, args...)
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
