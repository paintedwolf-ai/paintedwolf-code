package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fspath"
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
	records, err := ev.writeProgramProvenanceTargets(ctx, ev.core.queries.WithTx(tx), intent, programCustodyReservation{})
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
	recs := evidence.BuildProgramProvenanceRecords(roots, prov)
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

// ExternalCustody reads the session's record of files that came from outside.
// Each spelling of a path finds its own folder's record and no other's.
func (ev *sqlEvidence) ExternalCustody(ctx context.Context, sessionID, projectDir string) (evidence.RecordedOrigins, error) {
	roots, err := sessionCitationRoots(ctx, ev.core.queries, sessionID, projectDir)
	if err != nil {
		return nil, err
	}
	metaLedger, err := loadMetadataLedger(ctx, ev.core.queries, sessionID, roots)
	if err != nil {
		return nil, err
	}
	return evidence.LedgerOrigins{Ledger: metaLedger, Roots: roots}, nil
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
	fb, fbErr := rq.GetProgramPublicationFallback(ctx, db.GetProgramPublicationFallbackParams{SessionID: sessionID, ProgramID: programID})
	_ = rtx.Rollback()
	if errors.Is(fbErr, sql.ErrNoRows) {
		_, err := s.queries.AbandonProgramPublication(ctx, db.AbandonProgramPublicationParams{SessionID: sessionID, ProgramID: programID})
		return err
	}
	if fbErr != nil {
		return fbErr
	}
	return ev.commitPreparingFallback(ctx, sessionID, programID, fb)
}

func (ev *sqlEvidence) RecordProgramPublicationFallback(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) error {
	if prov.Origins == nil {
		prov.Origins = []evidence.FileOrigin{}
	}
	intent := programPublicationIntent{Target: target, Provenance: prov}
	if err := intent.requireStatedOrigins(); err != nil {
		return err
	}
	s := ev.core
	unlock := intent.lock(s)
	defer unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	row, err := q.GetProgramPublication(ctx, db.GetProgramPublicationParams{SessionID: target.SessionID, ProgramID: prov.ProgramID})
	if err != nil {
		return err
	}
	if programPublicationState(row.State) != programPublicationPreparing {
		return nil
	}
	// Merge with any earlier fallback recorded for the same preparing program.
	if existing, err := q.GetProgramPublicationFallback(ctx, db.GetProgramPublicationFallbackParams{SessionID: target.SessionID, ProgramID: prov.ProgramID}); err == nil {
		var prev programPublicationIntent
		if err := json.Unmarshal([]byte(existing.FallbackJson), &prev); err != nil {
			return err
		}
		for _, u := range prev.Provenance.ObservedURLs {
			intent.Provenance.ObservedURLs = appendUniqueURL(intent.Provenance.ObservedURLs, u)
		}
		intent.Provenance.UntrustedContent = intent.Provenance.UntrustedContent || prev.Provenance.UntrustedContent
		intent.Provenance.Origins = mergeFallbackOrigins(prev.Provenance.Origins, intent.Provenance.Origins)
		intent.Provenance.AnnouncedFiles = mergeAnnouncedUnpackFiles(prev.Provenance.AnnouncedFiles, intent.Provenance.AnnouncedFiles)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	data, err := json.Marshal(intent)
	if err != nil {
		return err
	}
	if len(data) > maxProgramPublicationIntentBytes {
		return fmt.Errorf("program publication fallback exceeds the storage limit")
	}
	fallbackJSON := string(data)
	digest := programPublicationDigest(fallbackJSON, nil)
	if err := q.UpsertProgramPublicationFallback(ctx, db.UpsertProgramPublicationFallbackParams{
		ProgramID: prov.ProgramID, SessionID: target.SessionID, FallbackJson: fallbackJSON, FallbackDigest: digest,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

func mergeFallbackOrigins(prev, next []evidence.FileOrigin) []evidence.FileOrigin {
	type originKey struct {
		path   string
		folder bool
	}
	merged := make([]evidence.FileOrigin, 0, len(prev)+len(next))
	index := make(map[originKey]int, len(prev)+len(next))
	add := func(entries []evidence.FileOrigin) {
		for _, entry := range entries {
			key := originKey{path: entry.Path, folder: entry.Folder}
			if idx, ok := index[key]; ok {
				for _, u := range entry.URLs {
					merged[idx].URLs = appendUniqueURL(merged[idx].URLs, u)
				}
				continue
			}
			var urls []string
			for _, u := range entry.URLs {
				urls = appendUniqueURL(urls, u)
			}
			index[key] = len(merged)
			merged = append(merged, evidence.FileOrigin{
				Path:   entry.Path,
				URLs:   urls,
				Folder: entry.Folder,
			})
		}
	}
	add(prev)
	add(next)
	return merged
}

func mergeAnnouncedUnpackFiles(prev, next []evidence.AnnouncedUnpackFile) []evidence.AnnouncedUnpackFile {
	merged := make([]evidence.AnnouncedUnpackFile, 0, len(prev)+len(next))
	index := make(map[string]int, len(prev)+len(next))
	add := func(entries []evidence.AnnouncedUnpackFile) {
		for _, entry := range entries {
			if idx, ok := index[entry.Path]; ok {
				for _, u := range entry.URLs {
					merged[idx].URLs = appendUniqueURL(merged[idx].URLs, u)
				}
				continue
			}
			var urls []string
			for _, u := range entry.URLs {
				urls = appendUniqueURL(urls, u)
			}
			entry.URLs = urls
			index[entry.Path] = len(merged)
			merged = append(merged, entry)
		}
	}
	add(prev)
	add(next)
	return merged
}

func appendUniqueURL(dst []string, u string) []string {
	for _, existing := range dst {
		if existing == u {
			return dst
		}
	}
	return append(dst, u)
}

// resolveAnnouncedUnpackOrigins filters announced unpack files against current
// disk state so only files actually created or replaced receive origins. Only
// os.ErrNotExist means the file was not unpacked; any other stat error fails
// recovery so the fallback record and preparing publication stay intact.
func resolveAnnouncedUnpackOrigins(announced []evidence.AnnouncedUnpackFile) ([]evidence.FileOrigin, error) {
	var out []evidence.FileOrigin
	for _, af := range announced {
		if af.AbsPath == "" || af.Path == "" || len(af.URLs) == 0 {
			continue
		}
		info, err := os.Lstat(af.AbsPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("stat announced unpack path %s: %w", af.Path, err)
		}
		if af.PreExists && samePreExtractionFile(info, af) {
			continue
		}
		out = append(out, evidence.FileOrigin{
			Path:   af.Path,
			Folder: false,
			URLs:   append([]string(nil), af.URLs...),
		})
	}
	return out, nil
}

func samePreExtractionFile(info os.FileInfo, af evidence.AnnouncedUnpackFile) bool {
	if info.Size() != af.PreSize || info.ModTime().UnixNano() != af.PreModTimeUnixNano {
		return false
	}
	if af.PreDevIno != "" {
		if dev, ino, ok := fspath.StatDevIno(info); ok {
			cur := strconv.FormatUint(dev, 10) + ":" + strconv.FormatUint(ino, 10)
			if cur != af.PreDevIno {
				return false
			}
		}
	}
	return true
}

func (ev *sqlEvidence) commitPreparingFallback(ctx context.Context, sessionID, programID string, fb db.GetProgramPublicationFallbackRow) error {
	if programPublicationDigest(fb.FallbackJson, nil) != fb.FallbackDigest {
		return fmt.Errorf("program publication fallback digest mismatch")
	}
	var intent programPublicationIntent
	dec := json.NewDecoder(strings.NewReader(fb.FallbackJson))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&intent); err != nil {
		return fmt.Errorf("read program publication fallback: %w", err)
	}
	if err := intent.requireStatedOrigins(); err != nil {
		return err
	}
	if intent.Target.SessionID != sessionID || intent.Provenance.ProgramID != programID {
		return fmt.Errorf("program publication fallback belongs to another program")
	}

	resolved, err := resolveAnnouncedUnpackOrigins(intent.Provenance.AnnouncedFiles)
	if err != nil {
		return err
	}
	intent.Provenance.Origins = mergeFallbackOrigins(intent.Provenance.Origins, resolved)
	intent.Provenance.AnnouncedFiles = nil

	s := ev.core
	unlock := intent.lock(s)
	defer unlock()
	release := bloblifecycle.AcquirePublication(s.dataDir)
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)

	if len(intent.Provenance.Origins) == 0 {
		// Nothing announced was actually written on disk: clear the fallback and abandon.
		if err := q.DeleteProgramPublicationFallback(ctx, programID); err != nil {
			return err
		}
		if _, err := q.AbandonProgramPublication(ctx, db.AbandonProgramPublicationParams{
			SessionID: sessionID, ProgramID: programID,
		}); err != nil {
			return err
		}
		return tx.Commit()
	}

	count, err := q.CommitPreparingProgramPublication(ctx, db.CommitPreparingProgramPublicationParams{
		SessionID: sessionID, ProgramID: programID, IntentDigest: fb.FallbackDigest,
	})
	if err != nil {
		return err
	}
	if count == 0 {
		row, err := q.GetProgramPublication(ctx, db.GetProgramPublicationParams{SessionID: sessionID, ProgramID: programID})
		if err != nil || programPublicationState(row.State) == programPublicationCommitted {
			return err
		}
		return fmt.Errorf("preparing program publication changed before fallback commit")
	}
	if err := q.DeleteProgramPublicationFallback(ctx, programID); err != nil {
		return err
	}
	reservation, err := intent.reserveCustody(ctx, q)
	if err != nil {
		return err
	}
	records, err := ev.writeProgramProvenanceTargets(ctx, q, intent, reservation)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	records.applyTrust(s, intent.Target)
	return nil
}
