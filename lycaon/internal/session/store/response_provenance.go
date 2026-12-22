package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

const (
	responseProvenanceReqPrefix  = "model_response_provenance:req:"
	responseProvenanceRespPrefix = "model_response_provenance:resp:"
)

// ErrResponseProvenanceConflict reports an attempt to reassign an already
// committed dispatched-request-to-response association in either direction.
var ErrResponseProvenanceConflict = errors.New("dispatched request and response provenance conflict")

func responseProvenanceReqKey(sessionID, requestID string) string {
	return responseProvenanceReqPrefix + strings.TrimSpace(sessionID) + ":" + strings.TrimSpace(requestID)
}

func responseProvenanceRespKey(sessionID, responseID string) string {
	return responseProvenanceRespPrefix + strings.TrimSpace(sessionID) + ":" + strings.TrimSpace(responseID)
}

// RecordResponseProvenanceTx immutably associates (sessionID, requestID) <-> responseID
// inside the caller's SQLite transaction. Identical replays succeed; conflicting
// reassignments in either direction fail with ErrResponseProvenanceConflict.
func RecordResponseProvenanceTx(ctx context.Context, q *db.Queries, sessionID, requestID, responseID string) error {
	sessionID = strings.TrimSpace(sessionID)
	requestID = strings.TrimSpace(requestID)
	responseID = strings.TrimSpace(responseID)
	if q == nil || sessionID == "" || requestID == "" || responseID == "" {
		return nil
	}
	reqKey := responseProvenanceReqKey(sessionID, requestID)
	respKey := responseProvenanceRespKey(sessionID, responseID)

	existingResp, err := q.GetStoreMetaValue(ctx, reqKey)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	if err == nil && strings.TrimSpace(existingResp) != responseID {
		return ErrResponseProvenanceConflict
	}

	existingReq, err := q.GetStoreMetaValue(ctx, respKey)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	if err == nil && strings.TrimSpace(existingReq) != requestID {
		return ErrResponseProvenanceConflict
	}

	if err := q.InsertStoreMetaIfAbsent(ctx, db.InsertStoreMetaIfAbsentParams{Key: reqKey, Value: responseID}); err != nil {
		return err
	}
	if err := q.InsertStoreMetaIfAbsent(ctx, db.InsertStoreMetaIfAbsentParams{Key: respKey, Value: requestID}); err != nil {
		return err
	}

	gotResp, err := q.GetStoreMetaValue(ctx, reqKey)
	if err != nil {
		return err
	}
	gotReq, err := q.GetStoreMetaValue(ctx, respKey)
	if err != nil {
		return err
	}
	if strings.TrimSpace(gotResp) != responseID || strings.TrimSpace(gotReq) != requestID {
		return ErrResponseProvenanceConflict
	}
	return nil
}

// RecordResponseProvenance commits an immutable 1-to-1 association between
// requestID and responseID in its own transaction when settlement does not run
// through SettleModelOutput.
func RecordResponseProvenance(ctx context.Context, sqlDB *db.Store, sessionID, requestID, responseID string) error {
	if sqlDB == nil {
		return nil
	}
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := RecordResponseProvenanceTx(ctx, db.New(sqlDB).WithTx(tx), sessionID, requestID, responseID); err != nil {
		return err
	}
	return tx.Commit()
}

// LookupCommittedResponseForRequest validates bidirectional provenance for
// (sessionID, requestID) and confirms that the referenced response is durably
// committed in messages or model_outputs.
func LookupCommittedResponseForRequest(ctx context.Context, sqlDB *db.Store, sessionID, requestID string) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	requestID = strings.TrimSpace(requestID)
	if sqlDB == nil || sessionID == "" || requestID == "" {
		return "", nil
	}
	q := db.New(sqlDB)
	responseID, err := q.GetStoreMetaValue(ctx, responseProvenanceReqKey(sessionID, requestID))
	if db.IsNoRows(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	responseID = strings.TrimSpace(responseID)
	if responseID == "" {
		return "", nil
	}
	backRequestID, err := q.GetStoreMetaValue(ctx, responseProvenanceRespKey(sessionID, responseID))
	if db.IsNoRows(err) {
		return "", ErrResponseProvenanceConflict
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(backRequestID) != requestID {
		return "", ErrResponseProvenanceConflict
	}
	var exists int
	err = sqlDB.QueryRowContext(ctx,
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

// ForgetSessionResponseProvenance deletes all persisted response provenance
// bindings owned by sessionID when the session is removed.
func ForgetSessionResponseProvenance(ctx context.Context, sqlDB *db.Store, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sqlDB == nil || sessionID == "" {
		return nil
	}
	_, err1 := sqlDB.ExecContext(ctx, `DELETE FROM store_meta WHERE key LIKE ?`, responseProvenanceReqPrefix+sessionID+":%")
	_, err2 := sqlDB.ExecContext(ctx, `DELETE FROM store_meta WHERE key LIKE ?`, responseProvenanceRespPrefix+sessionID+":%")
	return errors.Join(err1, err2)
}
