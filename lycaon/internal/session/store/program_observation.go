package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

func (ev *sqlEvidence) CommitProgramObservation(ctx context.Context, sessionID, tool string, receipt *api.CommandProgramReceipt, content string, check evidence.DeliveryCheck) (string, error) {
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
	if check != nil {
		if err := check(rec.Handle, content); err != nil {
			return "", err
		}
	}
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
	if len(prov.Origins) > 0 {
		paths := make([]string, len(prov.Origins))
		for i, origin := range prov.Origins {
			paths[i] = origin.Path
		}
		translated := pathsFromFolder(roots, projectDir, paths)
		origins := slices.Clone(prov.Origins)
		for i := range origins {
			origins[i].Path = translated[i]
		}
		prov.Origins = origins
	}
	recs := evidence.BuildProgramProvenanceRecordsForSession(roots, sessionID, prov)
	var inserted []evidence.Record
	for i := range recs {
		rec := &recs[i]
		rec.Origin = prov.Origin
		rec.Origin.ProgramID = strings.TrimSpace(prov.ProgramID)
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
func (ev *sqlEvidence) EvidenceVersion(ctx context.Context, sessionID, excludeWrite string) (evidence.CustodyVersion, error) {
	tx, err := ev.core.db.BeginReadTx(ctx)
	if err != nil {
		return evidence.CustodyVersion{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := ev.core.queries.WithTx(tx)
	maxSeq, err := q.MaxCustodySeq(ctx, sessionID)
	if err != nil {
		return evidence.CustodyVersion{}, err
	}
	pending, err := q.HasPendingFileWrites(ctx, db.HasPendingFileWritesParams{SessionID: sessionID, ExcludeWrite: excludeWrite})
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
	for _, path := range pathsFromFolder(origins.Roots, projectDir, paths) {
		content.Add(origins.Of(path, nil))
	}
	return content, nil
}

// pathsFromFolder spells paths that are relative to projectDir for a session that
// may work in another project folder, as a chat does for its worker. Absolute and
// labeled paths already name their folder.
func pathsFromFolder(roots evidence.CitationRoots, projectDir string, paths []string) []string {
	folder := slices.IndexFunc(roots.Roots, func(root projectroot.RootRef) bool {
		return filepath.Clean(root.Path) == filepath.Clean(projectDir)
	})
	if folder < 0 || roots.Roots[folder].ID == roots.ActiveRootID {
		return paths
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p != "" && !filepath.IsAbs(p) && !strings.HasPrefix(p, "@") {
			p = projectroot.DisplayPath(roots.Roots, roots.ActiveRootID, roots.Roots[folder].ID, evidence.NormalizeLedgerPath(p))
		}
		out = append(out, p)
	}
	return out
}

// AbandonProgramPublication is the single operation for giving up a preparing
// publication when a command fails before staging or is recovered after host
// loss: if an early fallback record exists, its verified written origins are
// settled; otherwise the publication transitions to abandoned.
func (ev *sqlEvidence) AbandonProgramPublication(ctx context.Context, sessionID, programID string) error {
	s := ev.core
	rtx, err := s.db.BeginReadTx(ctx)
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

type journalPage struct {
	Header json.RawMessage `json:"header"`
	Index  int             `json:"index"`
	Data   json.RawMessage `json:"data"`
}

func (ev *sqlEvidence) RecordProgramPublicationFallback(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) error {
	if prov.Origins == nil {
		prov.Origins = []evidence.FileOrigin{}
	}
	intent := programPublicationIntent{Target: target, Provenance: prov}
	header, pages, digest, err := intent.encode()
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
	if (prov.ProgramID == "") == (prov.DirectWriteID == "") {
		return fmt.Errorf("file publication needs one write identity")
	}
	if prov.ProgramID != "" {
		row, err := q.GetProgramPublication(ctx, db.GetProgramPublicationParams{SessionID: target.SessionID, ProgramID: prov.ProgramID})
		if err != nil {
			return err
		}
		if programPublicationState(row.State) != programPublicationPreparing {
			return fmt.Errorf("program is no longer preparing writes")
		}
	}
	for i, page := range pages {
		part, err := json.Marshal(journalPage{Header: json.RawMessage(header), Index: i, Data: json.RawMessage(page)})
		if err != nil {
			return err
		}
		if err := q.AppendProgramPublicationFallback(ctx, db.AppendProgramPublicationFallbackParams{
			WriteID: prov.WriteID(), ProgramID: sql.NullString{String: prov.ProgramID, Valid: prov.ProgramID != ""},
			SessionID: target.SessionID, ChatSessionID: target.ChatSessionID, FallbackJson: string(part), FallbackDigest: digest,
		}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Writes are appended in one transaction. A reader must see every page
// before the announced content can take part in an answer.
type journalReader struct {
	header, digest, sessionID, writeID string
	pages                              []string
	count                              int
}

func (r *journalReader) read(sessionID, writeID, data, digest string) (*programPublicationIntent, error) {
	var part journalPage
	if err := json.Unmarshal([]byte(data), &part); err != nil {
		return nil, err
	}
	if len(r.pages) == 0 {
		var header programPublicationHeader
		if err := json.Unmarshal(part.Header, &header); err != nil {
			return nil, err
		}
		if header.PageCount <= 0 {
			return nil, fmt.Errorf("missing file publication pages")
		}
		*r = journalReader{header: string(part.Header), digest: digest, sessionID: sessionID, writeID: writeID, count: header.PageCount}
	}
	if part.Index != len(r.pages) || r.header != string(part.Header) || r.digest != digest || r.writeID != writeID || r.sessionID != sessionID {
		return nil, fmt.Errorf("inconsistent file publication pages")
	}
	r.pages = append(r.pages, string(part.Data))
	if len(r.pages) != r.count {
		return nil, nil
	}
	intent, err := readPublication(r.header, r.pages, digest)
	if err != nil {
		return nil, err
	}
	if intent.Target.SessionID != sessionID || intent.Provenance.WriteID() != writeID {
		return nil, fmt.Errorf("file write belongs to another call")
	}
	*r = journalReader{}
	return &intent, nil
}

func (r *journalReader) finish() error {
	if len(r.pages) != 0 {
		return fmt.Errorf("incomplete file publication journal")
	}
	return nil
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

func (ev *sqlEvidence) recoverFileWrites(ctx context.Context, sessionID, programID string, rows []db.ListProgramPublicationFallbacksRow) error {
	portions := make([]programPublicationIntent, 0, len(rows))
	var combined programPublicationIntent
	var journal journalReader
	for _, fb := range rows {
		portion, err := journal.read(sessionID, programID, fb.FallbackJson, fb.FallbackDigest)
		if err != nil {
			return err
		}
		if portion == nil {
			continue
		}
		if len(portions) == 0 {
			combined.Target = portion.Target
			combined.Provenance.ProgramID = portion.Provenance.ProgramID
			combined.Provenance.DirectWriteID = portion.Provenance.DirectWriteID
			combined.Provenance.Tool = portion.Provenance.Tool
		} else if combined.Target != portion.Target || combined.Provenance.DirectWriteID != portion.Provenance.DirectWriteID {
			return fmt.Errorf("inconsistent write targets")
		}
		for _, u := range portion.Provenance.ObservedURLs {
			combined.Provenance.ObservedURLs = appendUniqueURL(combined.Provenance.ObservedURLs, u)
		}
		combined.Provenance.UntrustedContent = combined.Provenance.UntrustedContent || portion.Provenance.UntrustedContent
		combined.Provenance.Origins = mergeFallbackOrigins(combined.Provenance.Origins, portion.Provenance.Origins)
		portions = append(portions, *portion)
	}
	if err := journal.finish(); err != nil {
		return err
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
	if combined.Provenance.ProgramID != "" {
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

// RecoverDirectWrites runs before new calls can start. Direct calls have no
// retained command output to release, only the journal of possible writes.
func (ev *sqlEvidence) RecoverDirectWrites(ctx context.Context) error {
	var after string
	for {
		keys, err := ev.core.queries.ListInterruptedDirectWrites(ctx, db.ListInterruptedDirectWritesParams{
			AfterID: after, BatchSize: 64,
		})
		if err != nil || len(keys) == 0 {
			return err
		}
		for _, key := range keys {
			after = key.WriteID
			rows, err := ev.core.queries.ListProgramPublicationFallbacks(ctx, db.ListProgramPublicationFallbacksParams{
				SessionID: key.SessionID, WriteID: key.WriteID,
			})
			if err != nil {
				slog.WarnContext(ctx, "direct write origin recovery remains pending", "session_id", key.SessionID, "write_id", key.WriteID, "error", err)
				continue
			}
			if err := ev.recoverFileWrites(ctx, key.SessionID, key.WriteID, rows); err != nil {
				slog.WarnContext(ctx, "direct write origin recovery remains pending", "session_id", key.SessionID, "write_id", key.WriteID, "error", err)
				continue
			}
		}
	}
}
