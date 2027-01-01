package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	awaitstore "github.com/lycaon/lycaon/internal/await"
)

// SelectResult describes either an immediate delivery or an armed wait lease.
type SelectResult struct {
	Parked         bool                 `json:"parked"`
	DeliveryID     string               `json:"delivery_id,omitempty"`
	Matches        []RecordedMatch      `json:"matches,omitempty"`
	Terminal       *TerminalSelection   `json:"terminal,omitempty"`
	ActiveHandles  []string             `json:"active_handles,omitempty"`
	Lease          awaitstore.Lease     `json:"-"`
	Winner         awaitstore.Condition `json:"winner,omitempty"`
	OverflowNotice *OverflowSummary     `json:"overflow,omitempty"`
}

// TerminalSelection reports a selected handle that ended with no match to tell.
type TerminalSelection struct {
	Handle    string          `json:"handle"`
	Outcome   TerminalOutcome `json:"outcome"`
	ReceiptID string          `json:"receipt_id,omitempty"`
}

type wokeLease struct {
	lease  awaitstore.Lease
	winner awaitstore.Condition
}

func activeHandleNames(regs []Registration) []string {
	var out []string
	for _, r := range regs {
		if r.Lifecycle.State == StateLive {
			out = append(out, r.Handle)
		}
	}
	return out
}

func claimSelectedImmediateTx(ctx context.Context, s *Store, tx *sql.Tx, owner Owner, regs []Registration, destKind DestinationKind, destID string, now time.Time) (SelectResult, bool, error) {
	if len(regs) == 0 {
		return SelectResult{}, false, nil
	}
	if existing, ok, err := findCommittedDeliveryTx(ctx, tx, owner, destKind, destID); err != nil || ok {
		if ok {
			if hidden, filterErr := filterDeliveryTx(ctx, s, tx, owner, existing.Matches, nil); filterErr != nil {
				return SelectResult{}, false, filterErr
			} else if hidden {
				existing.OverflowNotice = nil
			}
			id := existing.DeliveryID
			if existing.Terminal != nil {
				id = existing.Terminal.ReceiptID
			}
			existing.Winner, err = buildWatchWinner(existing.Matches, existing.Terminal, existing.ActiveHandles, id, existing.OverflowNotice)
		}
		return existing, ok, err
	}

	nowStr := now.UTC().Format(time.RFC3339Nano)
	taken, err := takePendingTx(ctx, s, tx, owner, regs, false, nowStr)
	if err != nil {
		return SelectResult{}, false, err
	}
	claimed, overflow := taken.matches, taken.overflow

	if len(claimed) > 0 {
		projectID := owner.ProjectID
		if projectID == "" && len(regs) > 0 {
			projectID = regs[0].Owner.ProjectID
		}
		if err := acknowledgeOverflowTx(ctx, tx, overflow); err != nil {
			return SelectResult{}, false, err
		}
		if err := mintMatchReceiptsTx(ctx, s, tx, owner.SessionID, projectID, claimed); err != nil {
			return SelectResult{}, false, err
		}
		deliveryID := uuid.NewString()
		matchIDs := taken.matchIDs()
		for _, id := range matchIDs {
			if _, err := tx.ExecContext(ctx,
				`UPDATE watch_matches SET reservation_state = 'delivered', delivery_id = ? WHERE match_id = ?`,
				deliveryID, id); err != nil {
				return SelectResult{}, false, err
			}
		}
		for i := range regs {
			if err := releaseTerminalSlotTx(ctx, tx, &regs[i], nowStr); err != nil {
				return SelectResult{}, false, err
			}
		}
		active := activeHandleNames(regs)
		winner, err := buildWatchWinner(claimed, nil, active, deliveryID, overflow)
		if err != nil {
			return SelectResult{}, false, err
		}
		res := SelectResult{
			Parked:         false,
			DeliveryID:     deliveryID,
			Matches:        claimed,
			ActiveHandles:  active,
			Winner:         winner,
			OverflowNotice: overflow,
		}
		if err := insertCommittedDeliveryTx(ctx, tx, deliveryID, owner, destKind, destID, matchIDs, taken.watchIDs(), res, nowStr); err != nil {
			return SelectResult{}, false, err
		}
		return res, true, nil
	}

	for _, reg := range regs {
		if reg.Lifecycle.State != StateTerminal {
			continue
		}
		// A wait goes on for what is held back, but not past the watch's own expiry.
		if taken.heldBack[reg.WatchID] && reg.Lifecycle.ExpiresAt.After(now) {
			continue
		}
		receiptID := reg.Lifecycle.FinalReceiptID
		if receiptID == "" {
			var err error
			receiptID, err = latestDeliveryForWatchTx(ctx, tx, reg.WatchID)
			if err != nil {
				return SelectResult{}, false, err
			}
		}
		term := &TerminalSelection{
			Handle:    reg.Handle,
			Outcome:   reg.Lifecycle.Outcome,
			ReceiptID: receiptID,
		}
		active := activeHandleNames(regs)
		deliveryID := uuid.NewString()
		winner, err := buildWatchWinner(nil, term, active, receiptID, nil)
		if err != nil {
			return SelectResult{}, false, err
		}
		res := SelectResult{
			Parked:        false,
			DeliveryID:    deliveryID,
			Terminal:      term,
			ActiveHandles: active,
			Winner:        winner,
		}
		if err := insertCommittedDeliveryTx(ctx, tx, deliveryID, owner, destKind, destID, []string{}, []string{reg.WatchID}, res, nowStr); err != nil {
			return SelectResult{}, false, err
		}
		return res, true, nil
	}

	return SelectResult{}, false, nil
}

func settleSelectedLeasesForWatchTx(ctx context.Context, s *Store, tx *sql.Tx, watchID string, now time.Time) ([]wokeLease, error) {
	rows, err := tx.QueryContext(ctx, `SELECT wl.id, wl.session_id, COALESCE(wl.worker_job_id, ''), wl.project_id
		FROM watch_wait_selections wws
		JOIN wait_leases wl ON wl.id = wws.lease_id
		WHERE wws.watch_id = ? AND wl.status = 'armed'`, watchID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type candidate struct {
		leaseID, sessionID, workerJobID, projectID string
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.leaseID, &c.sessionID, &c.workerJobID, &c.projectID); err != nil {
			return nil, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()

	var woke []wokeLease
	nowStr := now.UTC().Format(time.RFC3339Nano)
	for _, c := range candidates {
		regs, err := loadLeaseSelectedRegsTx(ctx, tx, c.leaseID)
		if err != nil {
			return nil, err
		}
		owner := ScopeOwner(c.projectID, c.sessionID, c.workerJobID)
		res, ready, err := claimSelectedImmediateTx(ctx, s, tx, owner, regs, DestinationLease, c.leaseID, now)
		if err != nil || !ready {
			if err != nil {
				return nil, err
			}
			continue
		}
		winnerBytes, err := json.Marshal(res.Winner)
		if err != nil {
			return nil, err
		}
		result, err := tx.ExecContext(ctx,
			`UPDATE wait_leases SET status = 'resolved', winner_json = ?, updated_at = ?, resolved_at = ? WHERE id = ? AND status = 'armed'`,
			string(winnerBytes), nowStr, nowStr, c.leaseID)
		if err != nil {
			return nil, err
		}
		if n, _ := result.RowsAffected(); n == 1 {
			woke = append(woke, wokeLease{
				lease:  awaitstore.Lease{ID: c.leaseID, SessionID: c.sessionID, WorkerJobID: c.workerJobID, ProjectID: c.projectID},
				winner: res.Winner,
			})
		}
	}
	return woke, nil
}

func loadLeaseSelectedRegsTx(ctx context.Context, tx *sql.Tx, leaseID string) ([]Registration, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+registrationColumns+` FROM watch_registrations WHERE watch_id IN (SELECT watch_id FROM watch_wait_selections WHERE lease_id = ?) ORDER BY seq ASC`,
		leaseID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Registration
	for rows.Next() {
		reg, err := scanRegistration(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, reg)
	}
	return out, rows.Err()
}

type watchWinnerReport struct {
	DeliveryID    string             `json:"delivery_id"`
	ActiveHandles []string           `json:"active_handles"`
	Matches       []RecordedMatch    `json:"matches,omitempty"`
	Terminal      *TerminalSelection `json:"terminal,omitempty"`
	Overflow      *OverflowSummary   `json:"overflow,omitempty"`
}

func buildWatchWinner(matches []RecordedMatch, term *TerminalSelection, active []string, receiptID string, overflow *OverflowSummary) (awaitstore.Condition, error) {
	handles := make([]string, 0, len(matches)+1)
	seen := map[string]bool{}
	outcome := awaitstore.OutcomeMatched
	if term != nil {
		handles = append(handles, term.Handle)
		outcome = awaitstore.Outcome(term.Outcome)
	}
	for _, m := range matches {
		if m.Handle != "" && !seen[m.Handle] {
			seen[m.Handle] = true
			handles = append(handles, m.Handle)
		}
	}
	visible := presentMatches(matches)
	reportBytes, err := json.Marshal(watchWinnerReport{
		DeliveryID:    receiptID,
		ActiveHandles: active,
		Matches:       visible,
		Terminal:      term,
		Overflow:      overflow,
	})
	if err != nil {
		return awaitstore.Condition{}, err
	}
	return awaitstore.Condition{
		Kind:           ConditionWatchMatch,
		Outcome:        outcome,
		Handles:        handles,
		Report:         string(reportBytes),
		ReceiptHandles: matchReceiptHandles(visible),
	}, nil
}

func loadPendingMatchesTx(ctx context.Context, tx *sql.Tx, watchID string) ([]RecordedMatch, error) {
	rows, err := tx.QueryContext(ctx, `SELECT match_id, watch_id, seq, source_kind, source_occurrence_id,
		outcome, evidence_json, COALESCE(retained_ref, ''), restricted, COALESCE(receipt_handle, '')
		FROM watch_matches WHERE watch_id = ? AND reservation_state = 'pending' ORDER BY seq ASC`, watchID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []RecordedMatch
	for rows.Next() {
		var m RecordedMatch
		var evidenceStr string
		var restricted int
		if err := rows.Scan(&m.MatchID, &m.WatchID, &m.Seq, &m.SourceKind, &m.OccurrenceID,
			&m.Outcome, &evidenceStr, &m.RetainedRef, &restricted, &m.ReceiptHandle); err != nil {
			return nil, err
		}
		m.Evidence = json.RawMessage(evidenceStr)
		m.Restricted = restricted == 1
		out = append(out, m)
	}
	return out, rows.Err()
}

func releaseTerminalSlotTx(ctx context.Context, tx *sql.Tx, reg *Registration, nowStr string) error {
	if reg.Lifecycle.State != StateTerminal || reg.Lifecycle.SlotReleased {
		return nil
	}
	pending, err := countPendingMatchesTx(ctx, tx, reg.WatchID)
	if err != nil || pending > 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE watch_registrations SET slot_released = 1, updated_at = ? WHERE watch_id = ?`,
		nowStr, reg.WatchID); err != nil {
		return err
	}
	reg.Lifecycle.SlotReleased = true
	return nil
}

func findCommittedDeliveryTx(ctx context.Context, tx *sql.Tx, owner Owner, destKind DestinationKind, destID string) (SelectResult, bool, error) {
	var payload string
	err := tx.QueryRowContext(ctx,
		`SELECT payload_json FROM watch_deliveries WHERE session_id = ? AND destination_kind = ? AND destination_id = ? AND state = 'committed' AND COALESCE(worker_job_id,'')=?`,
		owner.SessionID, string(destKind), destID, owner.WorkerJobID).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return SelectResult{}, false, nil
	}
	if err != nil {
		return SelectResult{}, false, err
	}
	var res SelectResult
	if err := json.Unmarshal([]byte(payload), &res); err != nil {
		return SelectResult{}, false, err
	}
	return res, true, nil
}

func insertCommittedDeliveryTx(ctx context.Context, tx *sql.Tx, deliveryID string, owner Owner, destKind DestinationKind, destID string, matchIDs, watchIDs []string, res SelectResult, nowStr string) error {
	mJSON, err := json.Marshal(matchIDs)
	if err != nil {
		return err
	}
	wJSON, err := json.Marshal(watchIDs)
	if err != nil {
		return err
	}
	pJSON, err := json.Marshal(res)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO watch_deliveries
		(delivery_id, session_id, worker_job_id, destination_kind, destination_id, match_ids_json, watch_ids_json, payload_json, state, created_at, committed_at)
		VALUES (?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, 'committed', ?, ?)`,
		deliveryID, owner.SessionID, owner.WorkerJobID, string(destKind), destID,
		string(mJSON), string(wJSON), string(pJSON), nowStr, nowStr)
	return err
}

func latestDeliveryForWatchTx(ctx context.Context, tx *sql.Tx, watchID string) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT delivery_id FROM watch_deliveries
		WHERE state = 'committed' AND destination_kind != 'final_receipt'
		  AND EXISTS (SELECT 1 FROM json_each(watch_ids_json) WHERE value = ?)
		ORDER BY created_at DESC, delivery_id DESC LIMIT 1`, watchID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}
