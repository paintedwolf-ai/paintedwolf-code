package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
)

const (
	maxProgramPublicationIntentBytes     = 1 << 20
	maxProgramPublicationOriginPageBytes = 256 << 10
	maxProgramPublicationPage            = 256
)

// programPublicationState is the durable publication step of one program.
type programPublicationState string

const (
	programPublicationPreparing programPublicationState = "preparing"
	programPublicationStaged    programPublicationState = "staged"
	programPublicationCommitted programPublicationState = "committed"
	programPublicationAbandoned programPublicationState = "abandoned"
)

type programPublicationIntent struct {
	Target     evidence.ProgramProvenanceTarget `json:"target"`
	Provenance evidence.ProgramHTTPProvenance   `json:"provenance"`
}

func (i programPublicationIntent) affectsCustody() bool {
	return len(i.Provenance.Origins) > 0
}

func (i programPublicationIntent) sharesCustody() bool {
	return i.Target.ChatSessionID != "" && i.Target.ChatSessionID != i.Target.SessionID && i.affectsCustody()
}

func (i programPublicationIntent) lock(s *sqlCore) func() {
	return s.lockProvenanceTarget(i.Target.SessionID, i.Target.ChatSessionID, i.sharesCustody())
}

// requireStatedOrigins refuses an origin that is missing instead of stated.
func (i programPublicationIntent) requireStatedOrigins() error {
	if i.Provenance.Origins == nil {
		return fmt.Errorf("program publication intent has no list of file origins")
	}
	for _, origin := range i.Provenance.Origins {
		if origin.Path == "" || origin.URLs == nil {
			return fmt.Errorf("program publication intent has an incomplete origin for %q", origin.Path)
		}
	}
	return nil
}

type programPublicationHeader struct {
	Target           evidence.ProgramProvenanceTarget `json:"target"`
	ProgramID        string                           `json:"program_id"`
	UntrustedContent bool                             `json:"untrusted_content,omitempty"`
	ObservedURLs     []string                         `json:"observed_urls,omitempty"`
	URLSets          [][]string                       `json:"url_sets,omitempty"`
	PageCount        int                              `json:"page_count"`
	OriginCount      int                              `json:"origin_count"`
}

type compactFileOrigin struct {
	Path   string `json:"p"`
	URLSet *int   `json:"u"`
	Folder bool   `json:"f,omitempty"`
}

func decodeProgramPublicationIntent(headerJSON string, pageRows []db.ListProgramPublicationPagesRow, wantDigest string) (programPublicationIntent, error) {
	var header programPublicationHeader
	decoder := json.NewDecoder(strings.NewReader(headerJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&header); err != nil {
		return programPublicationIntent{}, fmt.Errorf("read program publication intent: %w", err)
	}
	if header.PageCount < 0 || header.OriginCount < 0 {
		return programPublicationIntent{}, fmt.Errorf("program publication header counts are invalid")
	}
	if len(pageRows) != header.PageCount {
		return programPublicationIntent{}, fmt.Errorf("program publication pages are incomplete: have %d, want %d", len(pageRows), header.PageCount)
	}
	pages := make([]string, len(pageRows))
	for i, row := range pageRows {
		if row.PageIndex != int64(i) {
			return programPublicationIntent{}, fmt.Errorf("program publication page %d is missing", i)
		}
		pages[i] = row.PageJson
	}
	if programPublicationDigest(headerJSON, pages) != wantDigest {
		return programPublicationIntent{}, fmt.Errorf("program publication intent digest mismatch")
	}
	origins := make([]evidence.FileOrigin, 0, header.OriginCount)
	for i, pageJSON := range pages {
		var entries []compactFileOrigin
		pageDec := json.NewDecoder(strings.NewReader(pageJSON))
		pageDec.DisallowUnknownFields()
		if err := pageDec.Decode(&entries); err != nil {
			return programPublicationIntent{}, fmt.Errorf("read program publication page %d: %w", i, err)
		}
		for _, entry := range entries {
			if entry.URLSet == nil {
				return programPublicationIntent{}, fmt.Errorf("program publication page %d has missing url set", i)
			}
			uIdx := *entry.URLSet
			if uIdx < 0 || uIdx >= len(header.URLSets) {
				return programPublicationIntent{}, fmt.Errorf("program publication page %d has invalid url set %d", i, uIdx)
			}
			urls := header.URLSets[uIdx]
			if urls == nil {
				return programPublicationIntent{}, fmt.Errorf("program publication has null url set %d", uIdx)
			}
			origins = append(origins, evidence.FileOrigin{
				Path:   entry.Path,
				URLs:   urls,
				Folder: entry.Folder,
			})
		}
	}
	if len(origins) != header.OriginCount {
		return programPublicationIntent{}, fmt.Errorf("program publication origin count mismatch: have %d, want %d", len(origins), header.OriginCount)
	}
	intent := programPublicationIntent{
		Target: header.Target,
		Provenance: evidence.ProgramHTTPProvenance{
			ProgramID:        header.ProgramID,
			UntrustedContent: header.UntrustedContent,
			ObservedURLs:     header.ObservedURLs,
			Origins:          origins,
		},
	}
	return intent, intent.requireStatedOrigins()
}

func (i programPublicationIntent) encode() (string, []string, string, error) {
	if err := i.requireStatedOrigins(); err != nil {
		return "", nil, "", err
	}
	p := i.Provenance
	for _, value := range []string{i.Target.SessionID, i.Target.ChatSessionID, i.Target.ProjectDir, p.ProgramID} {
		if !utf8.ValidString(value) {
			return "", nil, "", fmt.Errorf("program publication intent is not valid UTF-8")
		}
	}
	for _, value := range p.ObservedURLs {
		if !utf8.ValidString(value) {
			return "", nil, "", fmt.Errorf("program publication intent is not valid UTF-8")
		}
	}
	var urlSets [][]string
	urlSetIndex := map[string][]int{}
	internURLs := func(urls []string) (int, error) {
		for _, u := range urls {
			if !utf8.ValidString(u) {
				return 0, fmt.Errorf("program publication intent is not valid UTF-8")
			}
		}
		key := strings.Join(urls, "\x00")
		for _, idx := range urlSetIndex[key] {
			if slicesEqualStrings(urlSets[idx], urls) {
				return idx, nil
			}
		}
		idx := len(urlSets)
		copied := make([]string, len(urls))
		copy(copied, urls)
		urlSets = append(urlSets, copied)
		urlSetIndex[key] = append(urlSetIndex[key], idx)
		return idx, nil
	}

	var pages []string
	var buf strings.Builder
	flushPage := func() {
		if buf.Len() == 0 {
			return
		}
		buf.WriteByte(']')
		pages = append(pages, buf.String())
		buf.Reset()
	}
	for _, origin := range p.Origins {
		if !utf8.ValidString(origin.Path) {
			return "", nil, "", fmt.Errorf("program publication intent is not valid UTF-8")
		}
		uIdx, err := internURLs(origin.URLs)
		if err != nil {
			return "", nil, "", err
		}
		u := uIdx
		entryBytes, err := json.Marshal(compactFileOrigin{
			Path:   origin.Path,
			URLSet: &u,
			Folder: origin.Folder,
		})
		if err != nil {
			return "", nil, "", err
		}
		if 2+len(entryBytes) > maxProgramPublicationOriginPageBytes {
			return "", nil, "", fmt.Errorf("program publication origin exceeds the storage limit")
		}
		if buf.Len() > 0 && buf.Len()+1+len(entryBytes)+1 > maxProgramPublicationOriginPageBytes {
			flushPage()
		}
		if buf.Len() == 0 {
			buf.WriteByte('[')
		} else {
			buf.WriteByte(',')
		}
		buf.Write(entryBytes)
	}
	flushPage()

	header := programPublicationHeader{
		Target:           i.Target,
		ProgramID:        p.ProgramID,
		UntrustedContent: p.UntrustedContent,
		ObservedURLs:     p.ObservedURLs,
		URLSets:          urlSets,
		PageCount:        len(pages),
		OriginCount:      len(p.Origins),
	}
	headerBytes, err := json.Marshal(header)
	if err != nil {
		return "", nil, "", err
	}
	if len(headerBytes) > maxProgramPublicationIntentBytes {
		return "", nil, "", fmt.Errorf("program publication intent exceeds the storage limit")
	}
	headerJSON := string(headerBytes)
	return headerJSON, pages, programPublicationDigest(headerJSON, pages), nil
}

func slicesEqualStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func programPublicationDigest(header string, pages []string) string {
	h := sha256.New()
	h.Write([]byte(header))
	for _, page := range pages {
		h.Write([]byte{'\n'})
		h.Write([]byte(page))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (ev *sqlEvidence) BeginProgramPublication(ctx context.Context, sessionID, programID string) error {
	q := ev.core.queries
	count, err := q.BeginProgramPublication(ctx, db.BeginProgramPublicationParams{SessionID: sessionID, ProgramID: programID})
	if err != nil || count == 1 {
		return err
	}
	_, err = q.GetProgramPublication(ctx, db.GetProgramPublicationParams{SessionID: sessionID, ProgramID: programID})
	return err
}

func (ev *sqlEvidence) AbandonProgramPublication(ctx context.Context, sessionID, programID string) error {
	_, err := ev.core.queries.AbandonProgramPublication(ctx, db.AbandonProgramPublicationParams{SessionID: sessionID, ProgramID: programID})
	return err
}

func (ev *sqlEvidence) RecordProgramPublicationFallback(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) error {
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

func appendUniqueURL(dst []string, u string) []string {
	for _, existing := range dst {
		if existing == u {
			return dst
		}
	}
	return append(dst, u)
}

func (ev *sqlEvidence) StageProgramPublication(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) error {
	intent := programPublicationIntent{Target: target, Provenance: prov}
	data, pages, digest, err := intent.encode()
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
	key := db.GetProgramPublicationParams{SessionID: target.SessionID, ProgramID: prov.ProgramID}
	row, err := q.GetProgramPublication(ctx, key)
	if err != nil {
		return err
	}
	if programPublicationState(row.State) != programPublicationPreparing {
		if programPublicationState(row.State) == programPublicationAbandoned {
			return fmt.Errorf("program publication was abandoned")
		}
		if row.IntentDigest != digest {
			return fmt.Errorf("program publication already has a different intent")
		}
		return nil
	}

	reservation, err := intent.reserveCustody(ctx, q)
	if err != nil {
		return err
	}
	if err := q.DeleteProgramPublicationFallback(ctx, prov.ProgramID); err != nil {
		return err
	}
	if err := q.DeleteProgramPublicationPages(ctx, prov.ProgramID); err != nil {
		return err
	}
	for idx, pageJSON := range pages {
		if err := q.InsertProgramPublicationPage(ctx, db.InsertProgramPublicationPageParams{
			ProgramID: prov.ProgramID, PageIndex: int64(idx), PageJson: pageJSON,
		}); err != nil {
			return err
		}
	}
	count, err := q.StageProgramPublication(ctx, db.StageProgramPublicationParams{
		SessionID: target.SessionID, ProgramID: prov.ProgramID, IntentJson: data, IntentDigest: digest,
		PrimaryCustodyStart: int64(reservation.primary), ChatSessionID: reservation.chatSessionID,
		SharedCustodyStart: int64(reservation.shared),
	})
	if err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("program publication changed before staging")
	}
	return tx.Commit()
}

type programCustodyReservation struct {
	primary, shared int
	chatSessionID   string
}

func (i programPublicationIntent) reserveCustody(ctx context.Context, q *db.Queries) (programCustodyReservation, error) {
	var reservation programCustodyReservation
	if !i.affectsCustody() {
		return reservation, nil
	}
	primary, err := nextCustodySeq(ctx, q, i.Target.SessionID)
	if err != nil {
		return reservation, err
	}
	reservation.primary = primary
	if i.sharesCustody() {
		shared, err := nextCustodySeq(ctx, q, i.Target.ChatSessionID)
		if err != nil {
			return reservation, err
		}
		reservation.chatSessionID = i.Target.ChatSessionID
		reservation.shared = shared
	}
	return reservation, nil
}

func (ev *sqlEvidence) CommitProgramPublication(ctx context.Context, sessionID, programID string) error {
	s := ev.core
	key := db.GetProgramPublicationParams{SessionID: sessionID, ProgramID: programID}
	rtx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	rq := s.queries.WithTx(rtx)
	row, err := rq.GetProgramPublication(ctx, key)
	if err != nil {
		_ = rtx.Rollback()
		return err
	}
	if programPublicationState(row.State) == programPublicationCommitted {
		_ = rtx.Rollback()
		return nil
	}
	if programPublicationState(row.State) == programPublicationPreparing {
		fb, fbErr := rq.GetProgramPublicationFallback(ctx, db.GetProgramPublicationFallbackParams{SessionID: sessionID, ProgramID: programID})
		_ = rtx.Rollback()
		if errors.Is(fbErr, sql.ErrNoRows) {
			return fmt.Errorf("program publication has no staged intent")
		}
		if fbErr != nil {
			return fbErr
		}
		return ev.commitPreparingFallback(ctx, sessionID, programID, fb)
	}
	if programPublicationState(row.State) != programPublicationStaged {
		_ = rtx.Rollback()
		return fmt.Errorf("program publication has no staged intent")
	}
	pageRows, err := rq.ListProgramPublicationPages(ctx, programID)
	_ = rtx.Rollback()
	if err != nil {
		return err
	}
	intent, err := decodeProgramPublicationIntent(row.IntentJson, pageRows, row.IntentDigest)
	if err != nil {
		return err
	}
	if intent.Target.SessionID != sessionID || intent.Provenance.ProgramID != programID {
		return fmt.Errorf("program publication intent belongs to another program")
	}
	unlock := intent.lock(s)
	defer unlock()
	release := bloblifecycle.AcquirePublication(s.dataDir)
	defer release()
	reservation := programCustodyReservation{
		primary: int(row.PrimaryCustodyStart), shared: int(row.SharedCustodyStart),
	}
	if (reservation.primary > 0) != intent.affectsCustody() || (reservation.shared > 0) != intent.sharesCustody() {
		return fmt.Errorf("program publication custody reservation differs from intent")
	}
	return ev.commitStagedProgramPublication(ctx, intent, row.IntentDigest, reservation)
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

func (ev *sqlEvidence) commitStagedProgramPublication(ctx context.Context, intent programPublicationIntent, digest string, reservation programCustodyReservation) error {
	s := ev.core
	target := intent.Target
	programID := intent.Provenance.ProgramID
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	count, err := q.CommitProgramPublication(ctx, db.CommitProgramPublicationParams{
		SessionID: target.SessionID, ProgramID: programID, IntentDigest: digest,
	})
	if err != nil {
		return err
	}
	if count == 0 {
		// Another publisher can commit between reading the intent and taking the writer.
		row, err := q.GetProgramPublication(ctx, db.GetProgramPublicationParams{SessionID: target.SessionID, ProgramID: programID})
		if err != nil || (programPublicationState(row.State) == programPublicationCommitted && row.IntentDigest == digest) {
			return err
		}
		return fmt.Errorf("staged program publication changed before commit")
	}
	if err := q.DeleteProgramPublicationPages(ctx, programID); err != nil {
		return err
	}
	records, err := ev.writeProgramProvenanceTargets(ctx, q, intent, reservation)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	records.applyTrust(s, target)
	return nil
}

func (ev *sqlEvidence) MarkProgramPublicationMaterialized(ctx context.Context, sessionID, programID string) error {
	count, err := ev.core.queries.MarkProgramPublicationMaterialized(ctx, db.MarkProgramPublicationMaterializedParams{
		SessionID: sessionID, ProgramID: programID,
	})
	if err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("program publication must be committed before materialization")
	}
	return nil
}

func (ev *sqlEvidence) ListRecoverableProgramPublications(ctx context.Context, afterProgramID string, limit int) ([]evidence.ProgramPublicationKey, error) {
	if limit < 1 || limit > maxProgramPublicationPage {
		return nil, fmt.Errorf("invalid program publication page size")
	}
	rows, err := ev.core.queries.ListRecoverableProgramPublications(ctx, db.ListRecoverableProgramPublicationsParams{
		AfterProgramID: afterProgramID, PageSize: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	keys := make([]evidence.ProgramPublicationKey, 0, len(rows))
	for _, row := range rows {
		keys = append(keys, evidence.ProgramPublicationKey{SessionID: row.SessionID, ProgramID: row.ProgramID})
	}
	return keys, nil
}
