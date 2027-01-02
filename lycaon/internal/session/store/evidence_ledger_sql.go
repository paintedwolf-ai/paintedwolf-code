package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/contentblob"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/pkg/api"
)

type storedLineRangesPayload struct {
	Version        int                       `json:"v"`
	SourceDelivery *evidence.SourceDelivery  `json:"source_delivery,omitempty"`
	Ranges         []evidence.LineRange      `json:"ranges,omitempty"`
	PathsTouched   []string                  `json:"paths_touched,omitempty"`
	URLsTouched    []string                  `json:"urls_touched,omitempty"`
	URLTitles      map[string]string         `json:"url_titles,omitempty"`
	URLsShown      []string                  `json:"urls_shown,omitempty"`
	GrepLines      map[string]map[int]string `json:"grep_lines,omitempty"`
	PathTiers      map[string]string         `json:"path_tiers,omitempty"`
	// PathRoots maps path keys to the attached root IDs they were seen under; an
	// empty ID is unrooted.
	PathRoots         map[string][]string `json:"path_roots,omitempty"`
	Surface           string              `json:"surface,omitempty"`
	ArtifactID        string              `json:"artifact_id,omitempty"`
	FrameIndex        int                 `json:"frame_index,omitempty"`
	UntrustedContent  bool                `json:"untrusted_content,omitempty"`
	ExternalCustody   bool                `json:"external_custody,omitempty"`
	CustodyTree       bool                `json:"custody_tree,omitempty"`
	CustodySeq        int                 `json:"custody_seq,omitempty"`
	CustodyCoversUpTo *int                `json:"custody_covers_up_to,omitempty"`
	MintedWith        string              `json:"minted_with,omitempty"`
	MintedIn          string              `json:"minted_in,omitempty"`
	Program           string              `json:"program,omitempty"`
}

func evidenceLineRanges(rec evidence.Record) storedLineRangesPayload {
	aux := evidence.CloneRecordForStore(rec)
	return storedLineRangesPayload{
		Version:           1,
		SourceDelivery:    rec.SourceDelivery,
		Ranges:            rec.LineRanges,
		PathsTouched:      aux.PathsTouched,
		URLsTouched:       aux.URLsTouched,
		URLTitles:         aux.URLTitles,
		URLsShown:         aux.URLsShown,
		GrepLines:         aux.GrepLines,
		PathTiers:         aux.PathTiers,
		PathRoots:         aux.PathRoots,
		Surface:           rec.Surface,
		ArtifactID:        rec.ArtifactID,
		FrameIndex:        rec.FrameIndex,
		UntrustedContent:  aux.UntrustedContent,
		ExternalCustody:   aux.ExternalCustody,
		CustodyTree:       aux.CustodyTree,
		CustodySeq:        aux.CustodySeq,
		CustodyCoversUpTo: aux.CustodyCoversUpTo,
		MintedWith:        rec.Origin.Handle,
		MintedIn:          rec.Origin.SessionID,
		Program:           rec.Origin.ProgramID,
	}
}

func (p storedLineRangesPayload) encode() (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func decodeEvidenceLineRanges(raw string) (storedLineRangesPayload, error) {
	var payload storedLineRangesPayload
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return payload, fmt.Errorf("missing evidence record payload")
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return payload, err
	}
	if payload.Version != 1 {
		return payload, fmt.Errorf("unsupported evidence record payload version %d", payload.Version)
	}
	return payload, nil
}

func unmarshalEvidenceLineRanges(raw string, rec *evidence.Record) error {
	payload, err := decodeEvidenceLineRanges(raw)
	if err != nil {
		return err
	}
	rec.LineRanges = payload.Ranges
	rec.SourceDelivery = payload.SourceDelivery
	evidence.ApplyRecordAux(rec, evidence.RecordAux{
		PathsTouched:      payload.PathsTouched,
		URLsTouched:       payload.URLsTouched,
		URLTitles:         payload.URLTitles,
		URLsShown:         payload.URLsShown,
		GrepLines:         payload.GrepLines,
		PathTiers:         payload.PathTiers,
		PathRoots:         payload.PathRoots,
		UntrustedContent:  payload.UntrustedContent,
		ExternalCustody:   payload.ExternalCustody,
		CustodyTree:       payload.CustodyTree,
		CustodySeq:        payload.CustodySeq,
		CustodyCoversUpTo: payload.CustodyCoversUpTo,
	})
	rec.Surface = payload.Surface
	rec.ArtifactID = payload.ArtifactID
	rec.FrameIndex = payload.FrameIndex
	rec.Origin = evidence.Origin{Handle: payload.MintedWith, SessionID: payload.MintedIn, ProgramID: payload.Program}
	return nil
}

// unmarshalEvidenceBody restores rec.Body from its content blob. Missing blob files
// are tolerated so lost files do not break later turns.
func (s *sqlCore) unmarshalEvidenceBody(projectID, sha string, rec *evidence.Record) bool {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return false
	}
	blobStore := contentblob.StoreFor(s.dataDir, projectID)
	raw, err := contentblob.Read(blobStore, sha)
	if errors.Is(err, contentblob.ErrMissing) {
		if _, reported := s.lostBodies.LoadOrStore(sha, struct{}{}); !reported {
			slog.Error("evidence body file is missing; the record loads without its body",
				"project_id", projectID, "handle", rec.Handle, "sha256", sha)
		}
		return false
	}
	if err != nil {
		rec.Body = nil
		if !errors.Is(err, contentblob.ErrDamaged) {
			descriptors.Process().NoteError(err)
			slog.Warn("evidence body temporarily unavailable", "project_id", projectID, "handle", rec.Handle, "sha256", sha)
			return true
		}
		if _, reported := s.lostBodies.LoadOrStore("damaged:"+sha, struct{}{}); !reported {
			slog.Error("evidence body blob is damaged; record loaded with unavailable body",
				"project_id", projectID, "handle", rec.Handle, "sha256", sha, "error", err)
		}
		return true
	}
	if err := json.Unmarshal(raw, &rec.Body); err != nil {
		rec.Body = nil
		if _, reported := s.lostBodies.LoadOrStore("damaged:"+sha, struct{}{}); !reported {
			slog.Error("evidence body payload is damaged; record loaded with unavailable body",
				"project_id", projectID, "handle", rec.Handle, "sha256", sha, "error", err)
		}
		return true
	}
	return false
}

func evidenceOrdinalFromHandle(handle string) int {
	_, ord := evidence.ParseHandleOrdinal(handle)
	return ord
}

// evidenceRecordFromRow restores the columns; line ranges and body are separate.
func evidenceRecordFromRow(r db.ListEvidenceRecordsRow) evidence.Record {
	return evidence.Record{
		Handle:       r.Handle,
		SupersededBy: r.SupersededBy.String,
		Kind:         r.Kind,
		Shape:        r.Shape,
		Fidelity:     r.Fidelity,
		SourceTool:   r.SourceTool,
		Path:         r.Path,
		RootID:       r.RootID,
		URL:          r.Url,
		Truncated:    r.Truncated != 0,
		Survey:       r.Survey != 0,
	}
}

func (ev *sqlEvidence) LoadLedger(ctx context.Context, sessionID string) (evidence.Ledger, error) {
	return loadLedger(ctx, ev.core, ev.core.queries, sessionID)
}

func loadLedger(ctx context.Context, s *sqlCore, q *db.Queries, sessionID string) (evidence.Ledger, error) {
	if err := ctx.Err(); err != nil {
		return evidence.Ledger{}, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return evidence.Ledger{}, fmt.Errorf("session: empty session id")
	}
	rows, err := q.ListEvidenceRecords(ctx, sessionID)
	if err != nil {
		return evidence.Ledger{}, fmt.Errorf("load evidence ledger: %w", err)
	}
	roots, err := custodyRoots(ctx, s, q, sessionID)
	if err != nil {
		return evidence.Ledger{}, fmt.Errorf("load evidence ledger: %w", err)
	}
	records := make([]evidence.Record, 0, len(rows))
	var unavailable map[string]struct{}
	for _, r := range rows {
		rec := evidenceRecordFromRow(r)
		if err := unmarshalEvidenceLineRanges(r.LineRanges, &rec); err != nil {
			return evidence.Ledger{}, fmt.Errorf("decode line_ranges for %s: %w", rec.Handle, err)
		}
		if s.unmarshalEvidenceBody(r.ProjectID, r.ContentBlobSha256, &rec) {
			if unavailable == nil {
				unavailable = make(map[string]struct{})
			}
			unavailable[rec.Handle] = struct{}{}
		}
		evidence.StampDisplayKeys(roots, &rec)
		records = append(records, rec)
	}
	ledger := evidence.AssembleLedgerWithUnavailable(records, unavailable)
	own, err := ownWrites(ctx, q, sessionID, roots)
	if err != nil {
		return evidence.Ledger{}, err
	}
	// A later selection of records may leave out the one that names the origin.
	maps.DeleteFunc(own, func(path string, _ []string) bool {
		return evidence.ExternalCustody(ledger, []string{path}).Held
	})
	ledger.SetOwnWrites(own, roots.Areas)
	return ledger, nil
}

// ownWrites are the contents that the session's own writes stored in attached
// folders and in its own. A file it moved counts when the session wrote what it holds.
func ownWrites(ctx context.Context, q *db.Queries, sessionID string, roots evidence.CitationRoots) (map[string][]string, error) {
	if len(roots.Roots) == 0 && roots.Areas.Scratch == "" && roots.Areas.Output == "" {
		return nil, nil
	}
	projectID, err := q.GetSessionProjectID(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("resolve the project of the session's writes: %w", err)
	}
	rows, err := q.ListSessionStoredFiles(ctx, db.ListSessionStoredFilesParams{ProjectID: projectID, SessionID: sessionID})
	if err != nil {
		return nil, fmt.Errorf("load the session's own writes: %w", err)
	}
	outsideID, err := q.GetProjectOutsideRootID(ctx, projectID)
	if err != nil && !db.IsNoRows(err) {
		return nil, fmt.Errorf("resolve where the session's writes outside its folders are recorded: %w", err)
	}
	attached := roots.VisibleRootIDs()
	wrote := map[string]bool{}
	out := map[string][]string{}
	for _, row := range rows {
		if row.Op != string(api.SourceChangeOpRename) {
			wrote[row.ContentSha256] = true
		}
		if !wrote[row.ContentSha256] {
			continue
		}
		var key string
		if attached[row.RootID] {
			key = evidence.NormalizeLedgerPath(projectroot.DisplayPath(roots.Roots, roots.ActiveRootID, row.RootID, row.Path))
		} else if row.RootID == outsideID {
			key, _ = roots.Areas.DisplayAbs(projectroot.OutsideAbs(row.Path), "@")
		}
		if key == "" {
			continue
		}
		if !slices.Contains(out[key], row.ContentSha256) {
			out[key] = append(out[key], row.ContentSha256)
		}
	}
	return out, nil
}

func (ev *sqlEvidence) UpsertEvidenceRecord(ctx context.Context, sessionID string, rec evidence.Record) error {
	return upsertEvidenceRecordSQL(ctx, ev.core, sessionID, rec)
}

func upsertEvidenceRecordSQL(ctx context.Context, s *sqlCore, sessionID string, rec evidence.Record) error {
	unlock := s.lockMutation(sessionID)
	defer unlock()
	release := bloblifecycle.AcquirePublication(s.dataDir)
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	projectID, err := qtx.GetSessionProjectID(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("resolve evidence record project: %w", err)
	}
	if evidence.ReplacesWholeFileCustody(rec) && rec.CustodySeq() == 0 {
		seq, err := nextCustodySeq(ctx, qtx, sessionID)
		if err != nil {
			return err
		}
		rec.SetCustodySeq(seq)
	}
	text := screenedEvidenceText(ctx, projectID, sessionID, rec)
	rec.Path, rec.URL = text.Path, text.URL
	inserted, err := insertEvidenceRecord(ctx, qtx, s.dataDir, sessionID, projectID, rec, text)
	if err != nil {
		return err
	}
	if inserted {
		if err := search.SyncUntrustedLedgerWriteThrough(ctx, tx, projectID, sessionID, rec); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if inserted {
		bumpUntrusted(s, sessionID, rec)
		bumpSecretExposure(s, sessionID, rec)
	}
	return nil
}

func markSuperseded(ctx context.Context, q *db.Queries, sessionID, oldHandle, byHandle string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sessionID = strings.TrimSpace(sessionID)
	oldHandle = strings.TrimSpace(oldHandle)
	byHandle = strings.TrimSpace(byHandle)
	if sessionID == "" || oldHandle == "" || byHandle == "" {
		return nil
	}
	if err := q.MarkEvidenceRecordSuperseded(ctx, db.MarkEvidenceRecordSupersededParams{
		SupersededBy: db.NullString(byHandle),
		SessionID:    sessionID,
		Handle:       oldHandle,
		Handle_2:     byHandle,
	}); err != nil {
		return fmt.Errorf("mark evidence superseded: %w", err)
	}
	return nil
}
