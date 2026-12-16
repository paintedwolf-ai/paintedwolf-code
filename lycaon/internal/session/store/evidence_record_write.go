package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/lycaon/lycaon/internal/timelayout"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/contentblob"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
)

// MintWatchMatchReceiptTx mints one watch_match evidence record inside the
// caller's transaction so the match row and its ledger receipt commit together.
func (e *sqlEvidence) MintWatchMatchReceiptTx(ctx context.Context, tx *sql.Tx, sessionID, projectID, delivered string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if e == nil || e.core == nil || tx == nil {
		return "", fmt.Errorf("session: watch match receipt mint requires store and transaction")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", fmt.Errorf("session: watch match receipt mint requires session_id")
	}
	qtx := e.core.queries.WithTx(tx)
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		var err error
		projectID, err = qtx.GetSessionProjectID(ctx, sessionID)
		if err != nil {
			return "", fmt.Errorf("resolve watch match project: %w", err)
		}
	}
	ordinal, err := nextEvidenceOrdinal(ctx, qtx, sessionID, evidence.KindWatchMatch)
	if err != nil {
		return "", err
	}
	rec := evidence.NewWatchMatchRecord(ordinal, delivered)
	if _, err := writeEvidenceRecord(ctx, qtx, e.core.dataDir, sessionID, projectID, rec); err != nil {
		return "", err
	}
	return rec.Handle, nil
}

// CommitAdvisoryDetail persists screened overflow detail for an optional inline
// post-invoke advisory as an evidence record bound to sessionID, read by handle.
func (e *sqlEvidence) CommitAdvisoryDetail(ctx context.Context, sessionID, projectID, sourceTool, detail string, truncated bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if e == nil || e.core == nil {
		return "", fmt.Errorf("session: advisory detail commit requires store")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", fmt.Errorf("session: advisory detail commit requires session_id")
	}
	unlock := e.core.lockMutation(sessionID)
	defer unlock()
	release := bloblifecycle.AcquirePublication(e.core.dataDir)
	defer release()

	tx, err := e.core.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := e.core.queries.WithTx(tx)
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		projectID, err = qtx.GetSessionProjectID(ctx, sessionID)
		if err != nil {
			return "", fmt.Errorf("resolve advisory detail project: %w", err)
		}
	}
	ordinal, err := nextEvidenceOrdinal(ctx, qtx, sessionID, evidence.KindAdvisoryDetail)
	if err != nil {
		return "", err
	}
	rec := evidence.NewAdvisoryDetailRecord(ordinal, sourceTool, detail, truncated)
	if _, err := writeEvidenceRecord(ctx, qtx, e.core.dataDir, sessionID, projectID, rec); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return rec.Handle, nil
}

// writeEvidenceRecord publishes records and bodies within the caller's transaction and publication lease.
func writeEvidenceRecord(ctx context.Context, q *db.Queries, dataDir, sessionID, projectID string, rec evidence.Record) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	sessionID = strings.TrimSpace(sessionID)
	handle := strings.TrimSpace(rec.Handle)
	if sessionID == "" || handle == "" {
		return false, fmt.Errorf("session: upsert evidence requires session_id and handle")
	}
	lineRanges, err := marshalEvidenceLineRanges(rec)
	if err != nil {
		return false, err
	}
	sha, err := marshalEvidenceBody(ctx, q, dataDir, projectID, rec)
	if err != nil {
		return false, err
	}
	ordinal := evidenceOrdinalFromHandle(handle)
	truncated := 0
	if rec.Truncated {
		truncated = 1
	}
	survey := 0
	if rec.Survey {
		survey = 1
	}
	n, err := q.InsertEvidenceRecordIfAbsent(ctx, db.InsertEvidenceRecordIfAbsentParams{
		SessionID:         sessionID,
		ProjectID:         projectID,
		Handle:            handle,
		Ordinal:           int64(ordinal),
		Kind:              rec.Kind,
		Shape:             rec.Shape,
		Fidelity:          rec.Fidelity,
		SourceTool:        rec.SourceTool,
		MarksUntrusted:    boolInt(evidence.RecordMarksUntrustedContent(rec)),
		Path:              rec.Path,
		RootID:            rec.RootID,
		Url:               rec.URL,
		LineRanges:        lineRanges,
		ContentBlobSha256: sha,
		Truncated:         int64(truncated),
		Survey:            int64(survey),
	})
	if err != nil {
		return false, fmt.Errorf("upsert evidence record: %w", err)
	}
	return n > 0, nil
}

// marshalEvidenceBody stores captured bodies by digest in the caller's transaction.
func marshalEvidenceBody(ctx context.Context, q *db.Queries, dataDir, projectID string, rec evidence.Record) (string, error) {
	if len(rec.Body) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(rec.Body)
	if err != nil {
		return "", fmt.Errorf("marshal evidence body: %w", err)
	}
	blobStore := contentblob.StoreFor(dataDir, projectID)
	sha, byteSize, storedSize, err := contentblob.Write(ctx, blobStore, raw)
	if err != nil {
		return "", fmt.Errorf("write evidence body blob: %w", err)
	}
	if err := q.UpsertContentBlobObject(ctx, db.UpsertContentBlobObjectParams{
		ProjectID: projectID, Sha256: sha, ByteSize: byteSize, StoredSize: storedSize,
		CreatedAt: timelayout.Format(time.Now().UTC()),
	}); err != nil {
		return "", fmt.Errorf("upsert content blob object: %w", err)
	}
	return sha, nil
}
