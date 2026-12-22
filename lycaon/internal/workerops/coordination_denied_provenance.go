package workerops

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
)

const coordinationDeniedResponsePrefix = "coordination_denied_response:"

func coordinationDeniedResponseKey(sessionID, requestID string) string {
	return coordinationDeniedResponsePrefix + strings.TrimSpace(sessionID) + ":" + strings.TrimSpace(requestID)
}

func (t *CoordinationDeniedTracker) deleteResponseProvenanceKeysLocked(ctx context.Context, keys []string) {
	for _, k := range keys {
		if t.DB != nil {
			_, _ = t.DB.ExecContext(ctx, `DELETE FROM store_meta WHERE key = ?`, k)
		} else {
			delete(t.inMemResponses, k)
		}
	}
}

// RecordCoordinationDeniedResponse persists the durable association between a
// dispatched request ID and the committed assistant response ID that answered it.
func (t *CoordinationDeniedTracker) RecordCoordinationDeniedResponse(ctx context.Context, sessionID, requestID, responseID string) error {
	sessionID = strings.TrimSpace(sessionID)
	requestID = strings.TrimSpace(requestID)
	responseID = strings.TrimSpace(responseID)
	if t == nil || sessionID == "" || requestID == "" || responseID == "" {
		return nil
	}
	key := coordinationDeniedResponseKey(sessionID, requestID)
	if t.DB != nil {
		_, err := t.DB.ExecContext(ctx,
			`INSERT INTO store_meta (key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			key, responseID,
		)
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inMemResponses == nil {
		t.inMemResponses = map[string]string{}
	}
	t.inMemResponses[key] = responseID
	return nil
}

// committedResponseForRequest resolves the durably committed assistant response
// associated with a specific dispatched request ID.
func (t *CoordinationDeniedTracker) committedResponseForRequest(ctx context.Context, sessionID, requestID string) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	requestID = strings.TrimSpace(requestID)
	if sessionID == "" || requestID == "" {
		return "", nil
	}
	key := coordinationDeniedResponseKey(sessionID, requestID)
	if t.DB == nil {
		return t.inMemResponses[key], nil
	}
	var responseID string
	err := t.DB.QueryRowContext(ctx, `SELECT value FROM store_meta WHERE key = ?`, key).Scan(&responseID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	responseID = strings.TrimSpace(responseID)
	if responseID == "" {
		return "", nil
	}
	var exists int
	err = t.DB.QueryRowContext(ctx,
		`SELECT 1 WHERE EXISTS (
			SELECT 1 FROM messages WHERE id = ? AND session_id = ? AND role = 'assistant'
		) OR EXISTS (
			SELECT 1 FROM model_outputs WHERE message_id = ? AND session_id = ?
		)`,
		responseID, sessionID, responseID, sessionID,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if exists != 1 {
		return "", nil
	}
	return responseID, nil
}

func (t *CoordinationDeniedTracker) reconcileCommittedLocked(ctx context.Context, sessionID string, st *coordinationDeniedRecord) (bool, []string, error) {
	if len(st.BoundRequests) == 0 {
		return false, nil, nil
	}
	reqIDs := make([]string, 0, len(st.BoundRequests))
	for reqID := range st.BoundRequests {
		reqIDs = append(reqIDs, reqID)
	}
	sort.Strings(reqIDs)
	var changed bool
	var consumed []string
	for _, reqID := range reqIDs {
		occID, ok := st.BoundRequests[reqID]
		if !ok {
			continue
		}
		respID, err := t.committedResponseForRequest(ctx, sessionID, reqID)
		if err != nil {
			return changed, consumed, err
		}
		if respID == "" {
			continue
		}
		if applyCommittedAck(st, occID, reqID, respID) {
			changed = true
			consumed = append(consumed, coordinationDeniedResponseKey(sessionID, reqID))
		}
	}
	return changed, consumed, nil
}

func (t *CoordinationDeniedTracker) persistedNoticeSessionIDsLocked(ctx context.Context) ([]string, error) {
	if t.DB == nil {
		sessionIDs := make([]string, 0, len(t.bySess))
		for sid := range t.bySess {
			sessionIDs = append(sessionIDs, sid)
		}
		sort.Strings(sessionIDs)
		return sessionIDs, nil
	}
	rows, err := t.DB.QueryContext(ctx,
		`SELECT key FROM store_meta WHERE key LIKE ?`,
		coordinationDeniedMetaPrefix+"%",
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var sessionIDs []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		if sid, ok := strings.CutPrefix(k, coordinationDeniedMetaPrefix); ok && sid != "" {
			sessionIDs = append(sessionIDs, sid)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Strings(sessionIDs)
	return sessionIDs, nil
}

func (t *CoordinationDeniedTracker) reconcileAllSessionsLocked(ctx context.Context) error {
	sessionIDs, err := t.persistedNoticeSessionIDsLocked(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, sid := range sessionIDs {
		if t.hasPendingSpoolForSessionLocked(sid) {
			continue
		}
		st, err := t.loadStateLocked(ctx, sid)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		changed, consumed, err := t.reconcileCommittedLocked(ctx, sid, st)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !changed {
			continue
		}
		if err := t.saveStateLocked(ctx, sid, st); err != nil {
			errs = append(errs, err)
			continue
		}
		t.deleteResponseProvenanceKeysLocked(ctx, consumed)
	}
	return errors.Join(errs...)
}
