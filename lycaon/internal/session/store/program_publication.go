package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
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
	rtx, err := s.db.BeginReadTx(ctx)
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

func (ev *sqlEvidence) MarkProgramPublicationDamaged(ctx context.Context, sessionID, programID, damagedError string) error {
	damagedError = strings.TrimSpace(damagedError)
	if damagedError == "" {
		return fmt.Errorf("damaged program publication requires an error description")
	}
	const maxDamagedErrorBytes = 4096
	if len(damagedError) > maxDamagedErrorBytes {
		damagedError = strings.ToValidUTF8(damagedError[:maxDamagedErrorBytes], "")
	}
	count, err := ev.core.queries.MarkProgramPublicationDamaged(ctx, db.MarkProgramPublicationDamagedParams{
		SessionID: sessionID, ProgramID: programID, DamagedError: damagedError,
	})
	if err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("program publication must be committed and unmaterialized before recording damage")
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
		keys = append(keys, evidence.ProgramPublicationKey{
			SessionID: row.SessionID,
			ProgramID: row.ProgramID,
			State:     row.State,
		})
	}
	return keys, nil
}

// Both the pre-write journal and the staged publication page the entire
// payload, including addresses. An archive can name one source many times.
type programPublicationHeader struct {
	Target           evidence.ProgramProvenanceTarget `json:"target"`
	ProgramID        string                           `json:"program_id,omitempty"`
	DirectWriteID    string                           `json:"direct_write_id,omitempty"`
	Tool             string                           `json:"tool,omitempty"`
	UntrustedContent bool                             `json:"untrusted_content,omitempty"`
	PageCount        int                              `json:"page_count"`
	OriginCount      int                              `json:"origin_count"`
}

type publicationPayload struct {
	ObservedURLs []string                       `json:"observed_urls,omitempty"`
	URLSets      [][]string                     `json:"url_sets,omitempty"`
	Origins      []compactFileOrigin            `json:"origins"`
	Announced    []evidence.AnnouncedUnpackFile `json:"announced,omitempty"`
}

type compactFileOrigin struct {
	Path                string         `json:"p"`
	URLSet              *int           `json:"u"`
	Folder              bool           `json:"f,omitempty"`
	External            bool           `json:"e,omitempty"`
	ObservedCustodySeqs map[string]int `json:"s,omitempty"`
}

func (i programPublicationIntent) encode() (string, []string, string, error) {
	if err := i.requireStatedOrigins(); err != nil {
		return "", nil, "", err
	}
	p := i.Provenance
	for _, value := range []string{i.Target.SessionID, i.Target.ChatSessionID, i.Target.ProjectDir, p.ProgramID, p.DirectWriteID, p.Tool} {
		if !utf8.ValidString(value) {
			return "", nil, "", fmt.Errorf("invalid publication identity")
		}
	}
	payload := publicationPayload{
		ObservedURLs: p.ObservedURLs, Announced: p.AnnouncedFiles,
		Origins: make([]compactFileOrigin, 0, len(p.Origins)),
	}
	for _, file := range payload.Announced {
		if !utf8.ValidString(file.AbsPath) || !utf8.ValidString(file.Path) || !validAddresses(file.URLs) {
			return "", nil, "", fmt.Errorf("invalid unpack destination or addresses")
		}
	}
	if !validAddresses(p.ObservedURLs) {
		return "", nil, "", fmt.Errorf("invalid observed addresses")
	}
	sets := make(map[string]int)
	for _, origin := range p.Origins {
		if len(origin.Path) > maxProgramPublicationOriginPageBytes || !utf8.ValidString(origin.Path) || !validAddresses(origin.URLs) {
			return "", nil, "", fmt.Errorf("invalid publication path or addresses")
		}
		key, err := json.Marshal(origin.URLs)
		if err != nil {
			return "", nil, "", err
		}
		idx, found := sets[string(key)]
		if !found {
			idx = len(payload.URLSets)
			payload.URLSets = append(payload.URLSets, origin.URLs)
			sets[string(key)] = idx
		}
		payload.Origins = append(payload.Origins, compactFileOrigin{
			Path: origin.Path, URLSet: &idx, Folder: origin.Folder, External: origin.External, ObservedCustodySeqs: origin.ObservedCustodySeqs,
		})
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", nil, "", err
	}
	var pages []string
	for chunk := range slices.Chunk(body, maxProgramPublicationOriginPageBytes) {
		page, err := json.Marshal(chunk)
		if err != nil {
			return "", nil, "", err
		}
		pages = append(pages, string(page))
	}
	header, err := json.Marshal(programPublicationHeader{
		Target: i.Target, ProgramID: p.ProgramID, DirectWriteID: p.DirectWriteID, Tool: p.Tool,
		UntrustedContent: p.UntrustedContent, OriginCount: len(p.Origins), PageCount: len(pages),
	})
	if err != nil || len(header) > maxProgramPublicationIntentBytes {
		return "", nil, "", fmt.Errorf("invalid program publication header")
	}
	data := string(header)
	return data, pages, programPublicationDigest(data, pages), nil
}

func validAddresses(urls []string) bool {
	for _, u := range urls {
		if !utf8.ValidString(u) {
			return false
		}
	}
	return true
}

func decodeProgramPublicationIntent(headerJSON string, pageRows []db.ListProgramPublicationPagesRow, wantDigest string) (programPublicationIntent, error) {
	pages := make([]string, len(pageRows))
	for i, row := range pageRows {
		if row.PageIndex != int64(i) {
			return programPublicationIntent{}, fmt.Errorf("program publication page %d is missing", i)
		}
		pages[i] = row.PageJson
	}
	return readPublication(headerJSON, pages, wantDigest)
}

func readPublication(headerJSON string, pages []string, digest string) (programPublicationIntent, error) {
	var header programPublicationHeader
	decoder := json.NewDecoder(strings.NewReader(headerJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&header); err != nil {
		return programPublicationIntent{}, fmt.Errorf("read program publication intent: %w", err)
	}
	if len(pages) != header.PageCount || programPublicationDigest(headerJSON, pages) != digest {
		return programPublicationIntent{}, fmt.Errorf("incomplete or damaged program publication")
	}
	var data bytes.Buffer
	for _, page := range pages {
		var chunk []byte
		if err := json.Unmarshal([]byte(page), &chunk); err != nil {
			return programPublicationIntent{}, err
		}
		data.Write(chunk)
	}
	var payload publicationPayload
	decoder = json.NewDecoder(&data)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return programPublicationIntent{}, err
	}
	if payload.Origins == nil || len(payload.Origins) != header.OriginCount {
		return programPublicationIntent{}, fmt.Errorf("incomplete program publication origins")
	}
	origins := make([]evidence.FileOrigin, 0, len(payload.Origins))
	for _, entry := range payload.Origins {
		if entry.URLSet == nil || *entry.URLSet < 0 || *entry.URLSet >= len(payload.URLSets) {
			return programPublicationIntent{}, fmt.Errorf("missing program publication address set")
		}
		origins = append(origins, evidence.FileOrigin{
			Path: entry.Path, URLs: payload.URLSets[*entry.URLSet], Folder: entry.Folder,
			External: entry.External, ObservedCustodySeqs: entry.ObservedCustodySeqs,
		})
	}
	intent := programPublicationIntent{
		Target: header.Target,
		Provenance: evidence.ProgramHTTPProvenance{
			ProgramID: header.ProgramID, DirectWriteID: header.DirectWriteID, Tool: header.Tool,
			UntrustedContent: header.UntrustedContent, ObservedURLs: payload.ObservedURLs,
			Origins: origins, AnnouncedFiles: payload.Announced,
		},
	}
	return intent, intent.requireStatedOrigins()
}

// Read the journal, staged publications and committed rows at the same
// snapshot. Otherwise a transition between them can hide both records.
func (ev *sqlEvidence) readOrigins(ctx context.Context, sessionID, projectDir, excludeWrite string) (evidence.LedgerOrigins, error) {
	tx, err := ev.core.db.BeginReadTx(ctx)
	if err != nil {
		return evidence.LedgerOrigins{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := ev.core.queries.WithTx(tx)
	roots, err := sessionCitationRoots(ctx, q, sessionID, projectDir)
	if err != nil {
		return evidence.LedgerOrigins{}, err
	}
	ledger, err := loadMetadataLedger(ctx, q, sessionID, roots, excludeWrite)
	return evidence.LedgerOrigins{SessionID: sessionID, Ledger: ledger, Roots: roots}, err
}

func addPendingOrigins(ctx context.Context, q *db.Queries, sessionID, excludeWrite string, roots evidence.CitationRoots, ledger *evidence.Ledger) error {
	writes, err := q.ListPendingFileWrites(ctx, db.ListPendingFileWritesParams{
		SessionID: sessionID, ExcludeWrite: excludeWrite,
	})
	if err != nil {
		return err
	}
	var journal journalReader
	for _, row := range writes {
		intent, err := journal.read(row.SessionID, row.WriteID, row.FallbackJson, row.FallbackDigest)
		if err != nil {
			return err
		}
		if intent == nil {
			continue
		}
		ledger.IncludePending(roots, intent.Provenance.Origins)
		for _, file := range intent.Provenance.AnnouncedFiles {
			ledger.IncludePending(roots, []evidence.FileOrigin{{
				Path: file.Path, External: true, URLs: intent.Provenance.ObservedURLs,
			}})
		}
	}
	if err := journal.finish(); err != nil {
		return err
	}
	staged, err := q.ListPendingCustodyPublications(ctx, db.ListPendingCustodyPublicationsParams{
		SessionID: sessionID, ExcludeWrite: excludeWrite,
	})
	if err != nil {
		return err
	}
	for _, row := range staged {
		pages, err := q.ListProgramPublicationPages(ctx, row.ProgramID)
		if err != nil {
			return err
		}
		intent, err := decodeProgramPublicationIntent(row.IntentJson, pages, row.IntentDigest)
		if err != nil {
			return err
		}
		ledger.IncludePending(roots, intent.Provenance.Origins)
	}
	return nil
}
