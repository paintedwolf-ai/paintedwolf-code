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
)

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
	for _, portionJSON := range portions {
		digest := programPublicationDigest(portionJSON, nil)
		if err := q.AppendProgramPublicationFallback(ctx, db.AppendProgramPublicationFallbackParams{
			WriteID: prov.WriteID(), ProgramID: sql.NullString{String: prov.ProgramID, Valid: prov.ProgramID != ""},
			SessionID: target.SessionID, ChatSessionID: target.ChatSessionID, FallbackJson: portionJSON, FallbackDigest: digest,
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

func (ev *sqlEvidence) recoverFileWrites(ctx context.Context, sessionID, programID string, rows []db.ListProgramPublicationFallbacksRow) error {
	portions := make([]programPublicationIntent, 0, len(rows))
	var combined programPublicationIntent
	for i, fb := range rows {
		portion, err := decodeWriteIntent(sessionID, programID, fb.FallbackJson, fb.FallbackDigest)
		if err != nil {
			return err
		}
		if i == 0 {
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

func decodeWriteIntent(sessionID, writeID, data, digest string) (programPublicationIntent, error) {
	var portion programPublicationIntent
	if programPublicationDigest(data, nil) != digest {
		return portion, fmt.Errorf("program publication fallback digest mismatch")
	}
	dec := json.NewDecoder(strings.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&portion); err != nil {
		return portion, fmt.Errorf("read program publication fallback: %w", err)
	}
	if err := portion.requireStatedOrigins(); err != nil {
		return portion, err
	}
	if portion.Target.SessionID != sessionID || portion.Provenance.WriteID() != writeID {
		return portion, fmt.Errorf("file write belongs to another call")
	}
	return portion, nil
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
