package questionrelations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// ReadEvents reads the session's events, numbered in the view its permissions
// give. A wider or narrower grant is another view with another epoch, so a
// position from one is never taken for a position in the other.
func ReadEvents(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.EventsRow, []recordrelations.Incomplete, error) {
	if rc.Tx == nil {
		return nil, nil, errors.New("questionrelations: read transaction required")
	}
	sessionID := rc.sessionID()
	if sessionID == "" {
		return nil, nil, nil
	}
	shown, withheld := rc.wantedKinds(eventKinds, stringFilter(req, "kind"))
	view, ledgerEpoch, ok, err := rc.eventView(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	// Another epoch has no rows here.
	if epoch := stringFilter(req, "epoch"); epoch != "" && epoch != view {
		return nil, nil, nil
	}
	if !ok || len(shown) == 0 {
		return nil, withheld, nil
	}
	// Events are numbered when written, so a filter on kind leaves gaps instead
	// of numbering the rest again.
	rows, err := readMaterializedEventsTx(ctx, rc.Tx, view, ledgerEpoch, req.From, slices.Sorted(maps.Keys(shown)))
	return rows, withheld, err
}

// ReadEventBounds reads how far the numbering of the reader's view reaches,
// whichever of its rows the reader is shown. Before the first event it is empty.
func ReadEventBounds(ctx context.Context, rc ReaderContext) (recordrelations.Bounds, error) {
	if rc.Tx == nil {
		return recordrelations.Bounds{}, errors.New("questionrelations: read transaction required")
	}
	view, _, ok, err := rc.eventView(ctx, rc.sessionID())
	if err != nil || !ok {
		return recordrelations.Bounds{}, err
	}
	oldest, latest, err := questionledgers.VisibleBoundsTx(ctx, rc.Tx, view)
	return recordrelations.Bounds{Epoch: view, Oldest: oldest, Latest: latest}, err
}

// eventView returns the stored epoch of the numbering that the reader's
// permissions give, and whether there is one yet.
func (rc ReaderContext) eventView(ctx context.Context, sessionID string) (view, ledgerEpoch string, ok bool, err error) {
	ledgerEpoch, ok, err = questionledgers.ActiveEpochTx(ctx, rc.Tx)
	basis := rc.eventBasis()
	if err != nil || !ok || basis == "" {
		return "", "", false, err
	}
	view, ok, err = questionledgers.LookupVisibilityBasisTx(ctx, rc.Tx, sessionID, ledgerEpoch, basis)
	return view, ledgerEpoch, ok, err
}

func (rc ReaderContext) eventBasis() string {
	basis, _ := questionledgers.CanonicalBasis(func(kind string) bool {
		return rc.Reach.Readable(recordrelations.Kind(kind))
	})
	return basis
}

func readMaterializedEventsTx(ctx context.Context, tx *sql.Tx, visEpoch, activeLedgerEpoch string, from *int64, allowedKinds []string) ([]recordrelations.EventsRow, error) {
	// Events are numbered from 1.
	least := int64(1)
	if from != nil {
		least = *from
	}
	args := make([]any, 0, 3+len(allowedKinds))
	args = append(args, visEpoch, least, activeLedgerEpoch)
	for _, kind := range allowedKinds {
		args = append(args, kind)
	}
	// #nosec G202 -- only placeholders are composed; every kind is bound.
	rows, err := tx.QueryContext(ctx, `
		SELECT vs.seq, vs.visible_epoch, e.kind, e.task_id, e.requirement_id,
		       e.task_outcome, e.requirement_state
		FROM event_log_visible_seq vs
		JOIN event_log e ON e.global_seq = vs.global_seq
		WHERE vs.visible_epoch = ? AND vs.seq >= ? AND e.epoch = ?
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
		var taskID, reqID, taskOutcome, reqState sql.NullString
		if err := rows.Scan(&seq, &epoch, &kind, &taskID, &reqID, &taskOutcome, &reqState); err != nil {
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
		})
	}
	return out, rows.Err()
}
