package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// AllConditionKinds returns the sorted list of every watch source/condition kind.
func AllConditionKinds() []string {
	out := make([]string, 0, len(allWatchConditionKinds))
	for k := range allWatchConditionKinds {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// ModelDeliveryDestinations returns every watch delivery destination that shows
// matches to a model (request blocks/immediate waits, parked leases, and ambient wakes).
func ModelDeliveryDestinations() []DestinationKind {
	return []DestinationKind{DestinationRequest, DestinationLease, DestinationAmbientWake}
}

// MatchReceiptMint mints one durable watch_match receipt inside the watch
// claim transaction and returns its handle (for example "watch_match#1").
// The watch package imports neither internal/evidence nor internal/guidance;
// callers wire the ledger mint via Store.SetMatchReceiptMint.
type MatchReceiptMint func(ctx context.Context, tx *sql.Tx, sessionID, projectID, delivered string) (string, error)

// SetMatchReceiptMint installs the transactional evidence-receipt minter for delivered watch matches.
func (s *Store) SetMatchReceiptMint(fn MatchReceiptMint) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.matchReceiptMint = fn
	s.mu.Unlock()
}

func (s *Store) receiptMinter() MatchReceiptMint {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	fn := s.matchReceiptMint
	s.mu.RUnlock()
	return fn
}

// FormatDeliveredMatch formats one delivered match as the canonical line
// shared by prompt blocks and watch_match evidence record bodies.
func FormatDeliveredMatch(m RecordedMatch) string {
	return fmt.Sprintf("%s [%s/%s]: %s", m.Handle, m.SourceKind, m.Outcome, string(m.Evidence))
}

// mintMatchReceiptsTx ensures each claimed match owns a receipt_handle in
// watch_matches. Matches that already carry a receipt_handle are never minted
// again, preserving one receipt per match across release, retry and replay.
func mintMatchReceiptsTx(ctx context.Context, s *Store, tx *sql.Tx, sessionID, projectID string, matches []RecordedMatch) error {
	mint := s.receiptMinter()
	if mint == nil || len(matches) == 0 {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	projectID = strings.TrimSpace(projectID)
	if sessionID == "" {
		return nil
	}
	for i := range matches {
		if strings.TrimSpace(matches[i].ReceiptHandle) != "" {
			continue
		}
		handle, err := mint(ctx, tx, sessionID, projectID, FormatDeliveredMatch(matches[i]))
		if err != nil {
			return err
		}
		handle = strings.TrimSpace(handle)
		if handle == "" {
			continue
		}
		matches[i].ReceiptHandle = handle
		if _, err := tx.ExecContext(ctx,
			`UPDATE watch_matches SET receipt_handle = ? WHERE match_id = ? AND (receipt_handle IS NULL OR receipt_handle = '')`,
			handle, matches[i].MatchID); err != nil {
			return err
		}
	}
	return nil
}

// CommittedWatchMatchHandles returns the deduplicated watch_match receipt
// handles from deliveries committed for sessionID at or after since.
// A zero since returns handles from all committed deliveries for sessionID.
func (s *Store) CommittedWatchMatchHandles(ctx context.Context, sessionID string, since time.Time) ([]string, error) {
	if !s.Configured() {
		return nil, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT payload_json, COALESCE(committed_at, '')
		FROM watch_deliveries
		WHERE session_id = ? AND state = 'committed' AND destination_kind != 'final_receipt'
		ORDER BY committed_at ASC, delivery_id ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	seen := map[string]struct{}{}
	var handles []string
	for rows.Next() {
		var payloadJSON, committedAt string
		if err := rows.Scan(&payloadJSON, &committedAt); err != nil {
			return nil, err
		}
		if !since.IsZero() {
			ts, parseErr := time.Parse(time.RFC3339Nano, committedAt)
			if parseErr != nil || ts.Before(since) {
				continue
			}
		}
		var payload struct {
			Matches []RecordedMatch `json:"matches"`
		}
		if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
			continue
		}
		for _, m := range payload.Matches {
			h := strings.TrimSpace(m.ReceiptHandle)
			if h == "" {
				continue
			}
			if _, dup := seen[h]; dup {
				continue
			}
			seen[h] = struct{}{}
			handles = append(handles, h)
		}
	}
	return handles, rows.Err()
}

// WinnerMatchReceiptHandles extracts the deduplicated receipt handles from a
// serialized watchWinnerReport JSON string (as carried in awaitstore.Condition.Report).
func WinnerMatchReceiptHandles(report string) []string {
	report = strings.TrimSpace(report)
	if report == "" {
		return nil
	}
	var parsed watchWinnerReport
	if err := json.Unmarshal([]byte(report), &parsed); err != nil {
		return nil
	}
	return MatchReceiptHandles(parsed.Matches)
}

// MatchReceiptHandles returns the deduplicated non-empty receipt handles in match order.
func MatchReceiptHandles(matches []RecordedMatch) []string {
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		h := strings.TrimSpace(m.ReceiptHandle)
		if h == "" {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	return out
}
