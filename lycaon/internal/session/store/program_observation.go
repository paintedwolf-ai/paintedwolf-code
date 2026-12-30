package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/pkg/api"
)

func (ev *sqlEvidence) CommitProgramObservation(ctx context.Context, sessionID, tool string, receipt *api.CommandProgramReceipt, content string) (string, error) {
	rec := evidence.BuildProgramObservation(tool, receipt, content)
	if rec.Kind == "" {
		return "", nil
	}
	s := ev.core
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
	ordinal, err := nextEvidenceOrdinal(ctx, q, sessionID, rec.Kind)
	if err != nil {
		return "", err
	}
	rec.Handle = evidence.FormatHandle(rec.Kind, ordinal)
	if _, err := writeEvidenceRecord(ctx, q, s.dataDir, sessionID, projectID, rec); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if receipt != nil {
		evidence.BindUncreditedCommandHandle(sessionID, receipt.ID, rec.Handle)
	}
	bumpUntrusted(s, sessionID, rec)
	bumpSecretExposure(s, sessionID, rec)
	return rec.Handle, nil
}

// CommitProgramHTTPProvenance persists what a command program received from
// the network and the origins it gave files and folders.
func (ev *sqlEvidence) CommitProgramHTTPProvenance(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) (string, error) {
	intent := programPublicationIntent{Target: target, Provenance: prov}
	unlock := intent.lock(ev.core)
	defer unlock()
	release := bloblifecycle.AcquirePublication(ev.core.dataDir)
	defer release()
	tx, err := ev.core.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	q := ev.core.queries.WithTx(tx)
	if prov.DirectWriteID != "" {
		if err := q.DeleteProgramPublicationFallback(ctx, prov.DirectWriteID); err != nil {
			return "", err
		}
	}
	records, err := ev.writeProgramProvenanceTargets(ctx, q, intent, programCustodyReservation{})
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	records.applyTrust(ev.core, target)
	if len(records.primary) == 0 {
		return "", nil
	}
	return records.primary[0].Handle, nil
}

type programProvenanceWrites struct {
	primary, shared []evidence.Record
}

func (w programProvenanceWrites) applyTrust(s *sqlCore, target evidence.ProgramProvenanceTarget) {
	for _, rec := range w.primary {
		bumpUntrusted(s, target.SessionID, rec)
		bumpSecretExposure(s, target.SessionID, rec)
	}
	for _, rec := range w.shared {
		bumpUntrusted(s, target.ChatSessionID, rec)
		bumpSecretExposure(s, target.ChatSessionID, rec)
	}
}

func (ev *sqlEvidence) writeProgramProvenanceTargets(ctx context.Context, q *db.Queries, intent programPublicationIntent, reservation programCustodyReservation) (programProvenanceWrites, error) {
	target, prov := intent.Target, intent.Provenance
	var writes programProvenanceWrites
	projectID, err := q.GetSessionProjectID(ctx, target.SessionID)
	if err != nil {
		return writes, err
	}
	writes.primary, err = ev.writeProgramProvenance(ctx, q, target.SessionID, projectID, target.ProjectDir, prov, reservation.primary)
	if err != nil || !intent.sharesCustody() {
		return writes, err
	}
	chatProjectID, err := q.GetSessionProjectID(ctx, target.ChatSessionID)
	if err != nil {
		return writes, err
	}
	if chatProjectID != projectID {
		return writes, fmt.Errorf("program provenance spans different projects")
	}
	prov.UntrustedContent, prov.ObservedURLs = false, nil
	writes.shared, err = ev.writeProgramProvenance(ctx, q, target.ChatSessionID, chatProjectID, target.ProjectDir, prov, reservation.shared)
	return writes, err
}

func (s *sqlCore) lockProvenanceTarget(sessionID, chatID string, shared bool) func() {
	if !shared {
		return s.lockMutation(sessionID)
	}
	n := uint(len(s.mutationLocks))
	first, second := mutationShard(sessionID)%n, mutationShard(chatID)%n
	if first > second {
		first, second = second, first
	}
	s.mutationLocks[first].Lock()
	if first == second {
		return s.mutationLocks[first].Unlock
	}
	s.mutationLocks[second].Lock()
	return func() {
		s.mutationLocks[second].Unlock()
		s.mutationLocks[first].Unlock()
	}
}

func (ev *sqlEvidence) writeProgramProvenance(ctx context.Context, q *db.Queries, sessionID, projectID, projectDir string, prov evidence.ProgramHTTPProvenance, custodySeq int) ([]evidence.Record, error) {
	roots, err := sessionCitationRoots(ctx, q, sessionID, projectDir)
	if err != nil {
		return nil, err
	}
	recs := evidence.BuildProgramProvenanceRecordsForSession(roots, sessionID, prov)
	var inserted []evidence.Record
	for i := range recs {
		rec := &recs[i]
		ordinal, err := nextEvidenceOrdinal(ctx, q, sessionID, rec.Kind)
		if err != nil {
			return nil, err
		}
		rec.Handle = evidence.FormatHandle(rec.Kind, ordinal)
		if evidence.ReplacesWholeFileCustody(*rec) && rec.CustodySeq() == 0 {
			// One number for all of them: within a program the nearest origin holds.
			if custodySeq == 0 {
				if custodySeq, err = nextCustodySeq(ctx, q, sessionID); err != nil {
					return nil, err
				}
			}
			rec.SetCustodySeq(custodySeq)
		}
		ok, err := writeEvidenceRecord(ctx, q, ev.core.dataDir, sessionID, projectID, *rec)
		if err != nil {
			return nil, err
		}
		if ok {
			inserted = append(inserted, *rec)
		}
	}
	return inserted, nil
}

// EvidenceVersion must see the journal, staged writes and committed sequence
// together. A commit between reads could otherwise hide a pending write.
func (ev *sqlEvidence) EvidenceVersion(ctx context.Context, sessionID string) (evidence.CustodyVersion, error) {
	tx, err := ev.core.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return evidence.CustodyVersion{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := ev.core.queries.WithTx(tx)
	maxSeq, err := q.MaxCustodySeq(ctx, sessionID)
	if err != nil {
		return evidence.CustodyVersion{}, err
	}
	pending, err := q.HasPendingFileWrites(ctx, sessionID)
	if err != nil {
		return evidence.CustodyVersion{}, err
	}
	primaryStaged, err := q.MaxPrimaryStagedProgramCustodyStart(ctx, sessionID)
	if err != nil {
		return evidence.CustodyVersion{}, err
	}
	sharedStaged, err := q.MaxSharedStagedProgramCustodyStart(ctx, sessionID)
	if err != nil {
		return evidence.CustodyVersion{}, err
	}
	return evidence.CustodyVersion{
		MaxCustodySeq: int(maxSeq),
		HasStaged:     pending != 0 || primaryStaged > 0 || sharedStaged > 0,
	}, nil
}

// ExternalCustody reads the session's record of files that came from outside.
// Each spelling of a path finds its own folder's record and no other's.
func (ev *sqlEvidence) ExternalCustody(ctx context.Context, sessionID, projectDir, excludeWrite string) (evidence.RecordedOrigins, error) {
	return ev.readOrigins(ctx, sessionID, projectDir, excludeWrite)
}

// ExternalCustodyForPaths returns the external content any of paths holds in sessionID.
func (ev *sqlEvidence) ExternalCustodyForPaths(ctx context.Context, sessionID, projectDir string, paths []string) (evidence.ExternalContent, error) {
	if len(paths) == 0 {
		return evidence.ExternalContent{}, nil
	}
	origins, err := ev.readOrigins(ctx, sessionID, projectDir, "")
	if err != nil {
		return evidence.ExternalContent{}, err
	}
	var content evidence.ExternalContent
	for _, path := range paths {
		content.Add(origins.Of(path, nil))
	}
	return content, nil
}

// AbandonProgramPublication is the single operation for giving up a preparing
// publication when a command fails before staging or is recovered after host
// loss: if an early fallback record exists, its verified written origins are
// settled; otherwise the publication transitions to abandoned.
func (ev *sqlEvidence) AbandonProgramPublication(ctx context.Context, sessionID, programID string) error {
	s := ev.core
	rtx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	rq := s.queries.WithTx(rtx)
	row, err := rq.GetProgramPublication(ctx, db.GetProgramPublicationParams{SessionID: sessionID, ProgramID: programID})
	if errors.Is(err, sql.ErrNoRows) {
		_ = rtx.Rollback()
		return nil
	}
	if err != nil {
		_ = rtx.Rollback()
		return err
	}
	if programPublicationState(row.State) != programPublicationPreparing {
		_ = rtx.Rollback()
		return nil
	}
	rows, fbErr := rq.ListProgramPublicationFallbacks(ctx, db.ListProgramPublicationFallbacksParams{SessionID: sessionID, WriteID: programID})
	_ = rtx.Rollback()
	if fbErr != nil {
		return fbErr
	}
	if len(rows) == 0 {
		_, err := s.queries.AbandonProgramPublication(ctx, db.AbandonProgramPublicationParams{SessionID: sessionID, ProgramID: programID})
		return err
	}
	return ev.recoverFileWrites(ctx, sessionID, programID, rows)
}
