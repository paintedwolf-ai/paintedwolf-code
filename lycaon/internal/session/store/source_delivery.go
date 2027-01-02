package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// CommitDeliveredSource persists a confirmed source delivery and its evidence.
func (r *sqlEvidence) CommitDeliveredSource(ctx context.Context, sessionID string, observation evidence.DeliveredSourceObservation) (string, error) {
	s := r.core
	rec := observation.Record()
	if rec.SourceDelivery == nil {
		return "", fmt.Errorf("confirmed source delivery required")
	}
	unlock := s.lockMutation(sessionID)
	defer unlock()
	release := bloblifecycle.AcquirePublication(s.dataDir)
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	projectID, err := q.GetSessionProjectID(ctx, sessionID)
	if err != nil {
		return "", err
	}
	// The stored identity is the screened one.
	fact := screenedEvidenceText(ctx, projectID, sessionID, rec).Index.SourceDelivery
	roots, err := custodyRoots(ctx, s, q, sessionID)
	if err != nil {
		return "", err
	}
	existing, err := q.FindSourceDeliveryHandle(ctx, db.FindSourceDeliveryHandleParams{
		SessionID: sessionID, ResponseID: fact.ResponseID, DeliveryID: fact.DeliveryID,
		SourceSha256: fact.Source.SHA256, SourceID: fact.Source.SourceID, SourceRevision: fact.Source.Revision,
		SourceStartByte: fact.SourceStartByte, SourceEndByte: fact.SourceEndByte,
	})
	if err == nil {
		return existing, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	ordinal, err := nextEvidenceOrdinal(ctx, q, sessionID, rec.Kind)
	if err != nil {
		return "", err
	}
	rec.Handle = evidence.FormatHandle(rec.Kind, ordinal)
	// Bind confirmed bytes to the session root for citation identity.
	if id := evidence.ResolvePathIdentity(roots, rec.Path); id.ScopeRel != "" {
		rec.Path = id.ScopeRel
		rec.RootID = id.RootID
	}
	evidence.StampDisplayKeys(roots, &rec)
	live, metaLedger, nextSeq, err := loadCommitLedgers(ctx, q, sessionID, roots, rec, rec.Path != "")
	if err != nil {
		return "", err
	}
	if nextSeq > 0 {
		rec.SetCustodySeq(nextSeq)
	}
	if rec.Path != "" {
		evidence.ApplyExternalCustody(&rec, evidence.ExternalCustody(metaLedger, evidence.DisplayPathsForRecord(rec)))
	}
	if err := supersedePathsForRecord(ctx, q, sessionID, rec.Handle, rec, live); err != nil {
		return "", err
	}
	if _, err = writeEvidenceRecord(ctx, q, s.dataDir, sessionID, projectID, rec); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	bumpUntrusted(s, sessionID, rec)
	bumpSecretExposure(s, sessionID, rec)
	return rec.Handle, nil
}

// DeliveredSources returns each content of one file that the session read, the
// last one read first.
func (r *sqlEvidence) DeliveredSources(ctx context.Context, sessionID, rootID, path string) ([]toolcontract.SourcePin, error) {
	rows, err := r.core.queries.ListSourceDeliveries(ctx, db.ListSourceDeliveriesParams{SessionID: sessionID, Path: path, RootID: rootID})
	if err != nil {
		return nil, err
	}
	pins := make([]toolcontract.SourcePin, len(rows))
	for i, raw := range rows {
		stored, err := decodeEvidenceLineRanges(raw)
		if err != nil {
			return nil, err
		}
		pins[i] = stored.SourceDelivery.Source
	}
	return pins, nil
}

// DeliveredSourcePaths names the files in one folder that the session read.
func (r *sqlEvidence) DeliveredSourcePaths(ctx context.Context, sessionID, rootID, folder string) ([]string, error) {
	return r.core.queries.ListSourceDeliveryPathsUnder(ctx, db.ListSourceDeliveryPathsUnderParams{SessionID: sessionID, RootID: rootID, Folder: folder})
}

// ReadPaths returns up to limit distinct file paths this session has read,
// most recently read first, formatted for display across attached roots,
// along with the count of earlier distinct reads left out.
func (r *sqlEvidence) ReadPaths(ctx context.Context, sessionID string, limit int) ([]string, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || limit <= 0 {
		return nil, 0, nil
	}
	rows, err := r.core.queries.ListRecentSourceDeliveryPaths(ctx, db.ListRecentSourceDeliveryPathsParams{
		SessionID: sessionID,
		PageLimit: int64(limit),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list read paths: %w", err)
	}
	if len(rows) == 0 {
		return nil, 0, nil
	}
	roots, err := evidenceCitationRoots(ctx, r.core.queries, sessionID)
	if err != nil {
		return nil, 0, fmt.Errorf("resolve read path roots: %w", err)
	}
	seen := make(map[string]bool, len(rows))
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		rel := strings.TrimSpace(row.Path)
		if rel == "" {
			continue
		}
		display := rel
		if row.RootID != "" && len(roots.Roots) > 0 {
			if formatted := projectroot.DisplayPath(roots.Roots, roots.ActiveRootID, row.RootID, rel); formatted != "" {
				display = formatted
			}
		}
		if !seen[display] {
			seen[display] = true
			out = append(out, display)
		}
	}
	omitted := max(0, int(rows[0].TotalCount)-len(rows))
	return out, omitted, nil
}
