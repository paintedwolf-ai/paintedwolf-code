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
	"syscall"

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

// EvidenceVersion returns the session's highest committed custody_seq and
// whether any staged program publication holds an uncommitted custody
// reservation, each via an O(1) covering-index seek.
func (ev *sqlEvidence) EvidenceVersion(ctx context.Context, sessionID string) (evidence.CustodyVersion, error) {
	maxSeq, err := ev.core.queries.MaxCustodySeq(ctx, sessionID)
	if err != nil {
		return evidence.CustodyVersion{}, err
	}
	primaryStaged, err := ev.core.queries.MaxPrimaryStagedProgramCustodyStart(ctx, sessionID)
	if err != nil {
		return evidence.CustodyVersion{}, err
	}
	sharedStaged, err := ev.core.queries.MaxSharedStagedProgramCustodyStart(ctx, sessionID)
	if err != nil {
		return evidence.CustodyVersion{}, err
	}
	return evidence.CustodyVersion{
		MaxCustodySeq: int(maxSeq),
		HasStaged:     primaryStaged > 0 || sharedStaged > 0,
	}, nil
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

// ExternalCustodyForPaths returns the external content any of paths holds in sessionID.
func (ev *sqlEvidence) ExternalCustodyForPaths(ctx context.Context, sessionID, projectDir string, paths []string) (evidence.ExternalContent, error) {
	if len(paths) == 0 {
		return evidence.ExternalContent{}, nil
	}
	roots, err := sessionCitationRoots(ctx, ev.core.queries, sessionID, projectDir)
	if err != nil {
		return evidence.ExternalContent{}, err
	}
	metaLedger, err := loadMetadataLedger(ctx, ev.core.queries, sessionID, roots)
	if err != nil {
		return evidence.ExternalContent{}, err
	}
	keys := make([]string, 0, len(paths))
	for _, p := range paths {
		if key := evidence.CustodyKey(roots, p); key != "" {
			keys = append(keys, key)
		}
	}
	return evidence.ExternalCustody(metaLedger, keys), nil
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
	rows, fbErr := rq.ListProgramPublicationFallbacks(ctx, db.ListProgramPublicationFallbacksParams{SessionID: sessionID, ProgramID: programID})
	_ = rtx.Rollback()
	if fbErr != nil {
		return fbErr
	}
	if len(rows) == 0 {
		_, err := s.queries.AbandonProgramPublication(ctx, db.AbandonProgramPublicationParams{SessionID: sessionID, ProgramID: programID})
		return err
	}
	return ev.abandonPreparingWithFallback(ctx, sessionID, programID, rows)
}

const maxFallbackAnnouncedPerPortion = 256

func (ev *sqlEvidence) RecordProgramPublicationFallback(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) error {
	if prov.Origins == nil {
		prov.Origins = []evidence.FileOrigin{}
	}
	intent := programPublicationIntent{Target: target, Provenance: prov}
	if err := intent.requireStatedOrigins(); err != nil {
		return err
	}
	portions, err := splitFallbackPortions(intent)
	if err != nil {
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
	for _, portionJSON := range portions {
		digest := programPublicationDigest(portionJSON, nil)
		if err := q.AppendProgramPublicationFallback(ctx, db.AppendProgramPublicationFallbackParams{
			ProgramID: prov.ProgramID, SessionID: target.SessionID, FallbackJson: portionJSON, FallbackDigest: digest,
		}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func splitFallbackPortions(intent programPublicationIntent) ([]string, error) {
	if len(intent.Provenance.AnnouncedFiles) <= maxFallbackAnnouncedPerPortion {
		data, err := json.Marshal(intent)
		if err != nil {
			return nil, err
		}
		if len(data) <= maxProgramPublicationIntentBytes {
			return []string{string(data)}, nil
		}
	}
	announced := intent.Provenance.AnnouncedFiles
	base := intent
	base.Provenance.AnnouncedFiles = nil
	var out []string
	for start := 0; start < len(announced); {
		end := min(start+maxFallbackAnnouncedPerPortion, len(announced))
		for end > start {
			chunk := base
			if start > 0 {
				chunk.Provenance.Origins = []evidence.FileOrigin{}
			}
			chunk.Provenance.AnnouncedFiles = announced[start:end]
			data, err := json.Marshal(chunk)
			if err != nil {
				return nil, err
			}
			if len(data) <= maxProgramPublicationIntentBytes {
				out = append(out, string(data))
				start = end
				break
			}
			if end-start == 1 {
				return nil, fmt.Errorf("program publication fallback entry exceeds the storage limit")
			}
			end = start + (end-start)/2
		}
	}
	if len(out) == 0 {
		data, err := json.Marshal(base)
		if err != nil {
			return nil, err
		}
		if len(data) > maxProgramPublicationIntentBytes {
			return nil, fmt.Errorf("program publication fallback exceeds the storage limit")
		}
		out = append(out, string(data))
	}
	return out, nil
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
				merged[idx].External = merged[idx].External || entry.External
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
				Path:                entry.Path,
				External:            entry.External,
				URLs:                urls,
				Folder:              entry.Folder,
				ObservedCustodySeqs: entry.ObservedCustodySeqs,
			})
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

// resolveAnnouncedPortions evaluates announced unpack portions in order. For
// each path, the newest announcement whose pre-unpack state differs from what
// currently lies on disk wrote the file; older announcements for that path no
// longer count, and if none differs nobody wrote it. os.ErrNotExist and
// syscall.ENOTDIR both prove the path does not exist; any other stat error
// fails recovery so the fallback rows and preparing publication stay intact.
func resolveAnnouncedPortions(portions []programPublicationIntent) ([]evidence.FileOrigin, error) {
	var order []string
	winner := make(map[string][]string)
	for _, portion := range portions {
		for _, af := range portion.Provenance.AnnouncedFiles {
			urls := af.URLs
			if len(urls) == 0 {
				urls = portion.Provenance.ObservedURLs
			}
			external := portion.Provenance.UntrustedContent || len(urls) > 0
			if af.AbsPath == "" || af.Path == "" || !external {
				continue
			}
			info, err := os.Lstat(af.AbsPath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
					continue
				}
				return nil, fmt.Errorf("stat announced unpack path %s: %w", af.Path, err)
			}
			if af.PreExists && samePreExtractionFile(info, af) {
				continue
			}
			if _, seen := winner[af.Path]; !seen {
				order = append(order, af.Path)
			}
			winner[af.Path] = append([]string(nil), urls...)
		}
	}
	out := make([]evidence.FileOrigin, 0, len(order))
	for _, p := range order {
		out = append(out, evidence.FileOrigin{
			Path:     p,
			Folder:   false,
			External: true,
			URLs:     winner[p],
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

func (ev *sqlEvidence) abandonPreparingWithFallback(ctx context.Context, sessionID, programID string, rows []db.ListProgramPublicationFallbacksRow) error {
	portions := make([]programPublicationIntent, 0, len(rows))
	var combined programPublicationIntent
	for i, fb := range rows {
		if programPublicationDigest(fb.FallbackJson, nil) != fb.FallbackDigest {
			return fmt.Errorf("program publication fallback digest mismatch")
		}
		var portion programPublicationIntent
		dec := json.NewDecoder(strings.NewReader(fb.FallbackJson))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&portion); err != nil {
			return fmt.Errorf("read program publication fallback: %w", err)
		}
		if err := portion.requireStatedOrigins(); err != nil {
			return err
		}
		if portion.Target.SessionID != sessionID || portion.Provenance.ProgramID != programID {
			return fmt.Errorf("program publication fallback belongs to another program")
		}
		if i == 0 {
			combined.Target = portion.Target
			combined.Provenance.ProgramID = portion.Provenance.ProgramID
		}
		for _, u := range portion.Provenance.ObservedURLs {
			combined.Provenance.ObservedURLs = appendUniqueURL(combined.Provenance.ObservedURLs, u)
		}
		combined.Provenance.UntrustedContent = combined.Provenance.UntrustedContent || portion.Provenance.UntrustedContent
		combined.Provenance.Origins = mergeFallbackOrigins(combined.Provenance.Origins, portion.Provenance.Origins)
		portions = append(portions, portion)
	}

	resolved, err := resolveAnnouncedPortions(portions)
	if err != nil {
		return err
	}
	combined.Provenance.Origins = mergeFallbackOrigins(combined.Provenance.Origins, resolved)
	combined.Provenance.AnnouncedFiles = nil

	s := ev.core
	unlock := combined.lock(s)
	defer unlock()
	release := bloblifecycle.AcquirePublication(s.dataDir)
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)

	// Delete fallback rows before abandoning the output publication (trigger-enforced),
	// then record verified unpacked file origins in the same transaction. Output
	// publication always ends as abandoned because staging never completed.
	if err := q.DeleteProgramPublicationFallback(ctx, programID); err != nil {
		return err
	}
	count, err := q.AbandonProgramPublication(ctx, db.AbandonProgramPublicationParams{
		SessionID: sessionID, ProgramID: programID,
	})
	if err != nil {
		return err
	}
	if count == 0 {
		row, err := q.GetProgramPublication(ctx, db.GetProgramPublicationParams{SessionID: sessionID, ProgramID: programID})
		if err != nil || programPublicationState(row.State) == programPublicationAbandoned {
			return err
		}
		return fmt.Errorf("preparing program publication changed before fallback abandonment")
	}
	var records programProvenanceWrites
	if len(combined.Provenance.Origins) > 0 {
		reservation, err := combined.reserveCustody(ctx, q)
		if err != nil {
			return err
		}
		records, err = ev.writeProgramProvenanceTargets(ctx, q, combined, reservation)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(combined.Provenance.Origins) > 0 {
		records.applyTrust(s, combined.Target)
	}
	return nil
}
