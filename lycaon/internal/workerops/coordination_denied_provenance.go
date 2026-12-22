package workerops

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/session/store"
)

func inMemProvenanceSessionPrefix(sessionID string) string {
	sid := strings.TrimSpace(sessionID)
	return fmt.Sprintf("%d:%s:", len(sid), sid)
}

func inMemProvenanceKey(sessionID, id string) string {
	return inMemProvenanceSessionPrefix(sessionID) + strings.TrimSpace(id)
}

// RecordCoordinationDeniedResponse records the immutable 1-to-1 association
// between a dispatched request ID and its committed assistant response ID.
// Durable writes delegate to session/store; in-memory mode enforces the same
// bidirectional immutability without touching SQLite.
func (t *CoordinationDeniedTracker) RecordCoordinationDeniedResponse(ctx context.Context, sessionID, requestID, responseID string) error {
	sessionID = strings.TrimSpace(sessionID)
	requestID = strings.TrimSpace(requestID)
	responseID = strings.TrimSpace(responseID)
	if t == nil || sessionID == "" || requestID == "" || responseID == "" {
		return nil
	}
	if t.DB != nil {
		return store.RecordResponseProvenance(ctx, t.DB, sessionID, requestID, responseID)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inMemReqToResp == nil {
		t.inMemReqToResp = map[string]string{}
	}
	if t.inMemRespToReq == nil {
		t.inMemRespToReq = map[string]string{}
	}
	reqKey := inMemProvenanceKey(sessionID, requestID)
	respKey := inMemProvenanceKey(sessionID, responseID)
	if existingResp, ok := t.inMemReqToResp[reqKey]; ok && existingResp != responseID {
		return store.ErrResponseProvenanceConflict
	}
	if existingReq, ok := t.inMemRespToReq[respKey]; ok && existingReq != requestID {
		return store.ErrResponseProvenanceConflict
	}
	t.inMemReqToResp[reqKey] = responseID
	t.inMemRespToReq[respKey] = requestID
	return nil
}

// committedResponseForRequest resolves the durably committed assistant response
// associated with a specific dispatched request ID through the single store owner.
func (t *CoordinationDeniedTracker) committedResponseForRequest(ctx context.Context, sessionID, requestID string) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	requestID = strings.TrimSpace(requestID)
	if sessionID == "" || requestID == "" {
		return "", nil
	}
	if t.DB != nil {
		return store.LookupCommittedResponseForRequest(ctx, t.DB, sessionID, requestID)
	}
	respID := t.inMemReqToResp[inMemProvenanceKey(sessionID, requestID)]
	if respID == "" {
		return "", nil
	}
	if t.inMemRespToReq[inMemProvenanceKey(sessionID, respID)] != requestID {
		return "", store.ErrResponseProvenanceConflict
	}
	return respID, nil
}

func (t *CoordinationDeniedTracker) reconcileCommittedLocked(ctx context.Context, sessionID string, st *coordinationDeniedRecord) (bool, error) {
	if len(st.BoundRequests) == 0 {
		return false, nil
	}
	reqIDs := make([]string, 0, len(st.BoundRequests))
	for reqID := range st.BoundRequests {
		reqIDs = append(reqIDs, reqID)
	}
	sort.Strings(reqIDs)
	var changed bool
	for _, reqID := range reqIDs {
		occID, ok := st.BoundRequests[reqID]
		if !ok {
			continue
		}
		respID, err := t.committedResponseForRequest(ctx, sessionID, reqID)
		if err != nil {
			return changed, err
		}
		if respID == "" {
			continue
		}
		if applyCommittedAck(st, occID, reqID, respID) {
			changed = true
		}
	}
	return changed, nil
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
		changed, err := t.reconcileCommittedLocked(ctx, sid, st)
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
	}
	return errors.Join(errs...)
}
