package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/contentblob"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/timelayout"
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

// writeEvidenceRecord screens and publishes a record within the caller's transaction and publication lease.
func writeEvidenceRecord(ctx context.Context, q *db.Queries, dataDir, sessionID, projectID string, rec evidence.Record) (bool, error) {
	return insertEvidenceRecord(ctx, q, dataDir, sessionID, projectID, rec, screenedEvidenceText(ctx, projectID, sessionID, rec))
}

// insertEvidenceRecord stores text as everything the record says.
func insertEvidenceRecord(ctx context.Context, q *db.Queries, dataDir, sessionID, projectID string, rec evidence.Record, text evidenceText) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	sessionID = strings.TrimSpace(sessionID)
	handle := strings.TrimSpace(rec.Handle)
	if sessionID == "" || handle == "" {
		return false, fmt.Errorf("session: upsert evidence requires session_id and handle")
	}
	lineRanges, err := text.Index.encode()
	if err != nil {
		return false, err
	}
	sha, err := writeEvidenceBody(ctx, q, dataDir, projectID, text.body)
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
		Path:              text.Path,
		RootID:            rec.RootID,
		Url:               text.URL,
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

// writeEvidenceBody stores a captured body by digest in the caller's transaction.
func writeEvidenceBody(ctx context.Context, q *db.Queries, dataDir, projectID string, body []string) (string, error) {
	if len(body) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(body)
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

// RescreenEvidence applies the current policy to every recorded result of a
// session and returns how many it rewrote. A result it could not rewrite stays
// as it was, and the next call screens it again.
func (ev *sqlEvidence) RescreenEvidence(ctx context.Context, sessionID string) (int, error) {
	projectID, rows, err := ev.settledEvidence(ctx, sessionID)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	redact := textRedactorForStore(messageScreenContext(ctx, projectID, sessionID))
	if redact == nil {
		return 0, nil
	}
	rewritten := 0
	var failed error
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return rewritten, errors.Join(failed, err)
		}
		changed, err := ev.rescreenRecord(ctx, sessionID, row, redact)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("result %s: %w", row.Handle, err))
		}
		if changed {
			rewritten++
		}
	}
	if database, ok := ev.core.db.(*db.Store); ok && rewritten > 0 {
		database.RequestWALTruncation()
	}
	return rewritten, failed
}

// settledEvidence lists a session's records from the writer. Results screen
// themselves inside their own write transaction, so one committing now lands
// before this list, and a later one is screened under the evidence held now.
func (ev *sqlEvidence) settledEvidence(ctx context.Context, sessionID string) (string, []db.ListEvidenceRecordsRow, error) {
	tx, err := ev.core.db.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := ev.core.queries.WithTx(tx)
	projectID, err := q.GetSessionProjectID(ctx, sessionID)
	if err != nil {
		return "", nil, err
	}
	rows, err := q.ListEvidenceRecords(ctx, sessionID)
	return projectID, rows, err
}

func (ev *sqlEvidence) rescreenRecord(ctx context.Context, sessionID string, row db.ListEvidenceRecordsRow, redact func(string) string) (bool, error) {
	// Most records need no change and hold no write transaction to find out.
	if _, changed, err := ev.rescreenedText(ctx, row, redact); err != nil || !changed {
		return false, err
	}
	return ev.replaceEvidenceText(ctx, sessionID, row.Handle, redact)
}

// rescreenedText screens what a record says and reports whether that changed it.
func (ev *sqlEvidence) rescreenedText(ctx context.Context, row db.ListEvidenceRecordsRow, redact func(string) string) (evidenceText, bool, error) {
	index, err := decodeEvidenceLineRanges(row.LineRanges)
	if err != nil {
		return evidenceText{}, false, err
	}
	text := evidenceText{Path: row.Path, URL: row.Url, Index: index}
	if row.ContentBlobSha256 != "" {
		raw, err := contentblob.Read(contentblob.StoreFor(ev.core.dataDir, row.ProjectID), row.ContentBlobSha256)
		switch {
		case errors.Is(err, contentblob.ErrMissing), errors.Is(err, contentblob.ErrDamaged):
			// No reader can recover text from it either.
		case err != nil:
			return evidenceText{}, false, err
		default:
			if err := json.Unmarshal(raw, &text.body); err != nil {
				return evidenceText{}, false, err
			}
		}
	}
	screened, changed := text.screen(redact)
	return screened, changed, nil
}

// replaceEvidenceText screens the stored record, points it and its search rows at the copy
// and offers the earlier body for reclamation; other rows may still refer to it.
func (ev *sqlEvidence) replaceEvidenceText(ctx context.Context, sessionID, handle string, redact func(string) string) (bool, error) {
	s := ev.core
	unlock := s.lockMutation(sessionID)
	defer unlock()
	release := bloblifecycle.AcquirePublication(s.dataDir)
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	stored, err := q.GetEvidenceRecord(ctx, db.GetEvidenceRecordParams{SessionID: sessionID, Handle: handle})
	if db.IsNoRows(err) {
		// The record can be deleted with its session meanwhile.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	row := db.ListEvidenceRecordsRow(stored)
	text, changed, err := ev.rescreenedText(ctx, row, redact)
	if err != nil || !changed {
		return false, err
	}
	lineRanges, err := text.Index.encode()
	if err != nil {
		return false, err
	}
	sha := row.ContentBlobSha256
	if len(text.body) > 0 {
		if sha, err = writeEvidenceBody(ctx, q, s.dataDir, row.ProjectID, text.body); err != nil {
			return false, err
		}
	}
	if _, err := q.ReplaceEvidenceRecordText(ctx, db.ReplaceEvidenceRecordTextParams{
		Path: text.Path, Url: text.URL, LineRanges: lineRanges, ContentBlobSha256: sha,
		SessionID: sessionID, Handle: row.Handle,
	}); err != nil {
		return false, err
	}
	if row.ContentBlobSha256 != "" && row.ContentBlobSha256 != sha {
		if err := q.QueueContentBlobReclaim(ctx, db.QueueContentBlobReclaimParams{
			ProjectID: row.ProjectID, Sha256: row.ContentBlobSha256,
		}); err != nil {
			return false, err
		}
	}
	before := evidenceRecordFromRow(row)
	after := before
	after.Path, after.URL, after.UntrustedContent = text.Path, text.URL, text.Index.UntrustedContent
	if err := search.SyncRescreenedRecordWriteThrough(ctx, tx, row.ProjectID, sessionID, before, after); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
