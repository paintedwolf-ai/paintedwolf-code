package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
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

// LastDeliveredSource returns the source of the newest window that the session
// read of one file. It reports false when the session read none.
func (r *sqlEvidence) LastDeliveredSource(ctx context.Context, sessionID, rootID, path string) (toolcontract.SourcePin, bool, error) {
	raw, err := r.core.queries.LatestSourceDelivery(ctx, db.LatestSourceDeliveryParams{SessionID: sessionID, Path: path, RootID: rootID})
	if errors.Is(err, sql.ErrNoRows) {
		return toolcontract.SourcePin{}, false, nil
	}
	if err != nil {
		return toolcontract.SourcePin{}, false, err
	}
	stored, err := decodeEvidenceLineRanges(raw)
	if err != nil {
		return toolcontract.SourcePin{}, false, err
	}
	return stored.SourceDelivery.Source, true, nil
}

// DeliveredSourcePaths names the files in one folder that the session read.
func (r *sqlEvidence) DeliveredSourcePaths(ctx context.Context, sessionID, rootID, folder string) ([]string, error) {
	return r.core.queries.ListSourceDeliveryPathsUnder(ctx, db.ListSourceDeliveryPathsUnderParams{SessionID: sessionID, RootID: rootID, Folder: folder})
}
