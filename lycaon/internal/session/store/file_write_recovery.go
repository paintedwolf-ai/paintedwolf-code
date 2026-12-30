package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fspath"
)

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
			rows, err := ev.core.queries.ListProgramPublicationFallbacks(ctx, db.ListProgramPublicationFallbacksParams{
				SessionID: key.SessionID, WriteID: key.WriteID,
			})
			if err != nil {
				return err
			}
			if err := ev.recoverFileWrites(ctx, key.SessionID, key.WriteID, rows); err != nil {
				return err
			}
			after = key.WriteID
		}
	}
}
