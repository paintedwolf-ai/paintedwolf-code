package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func nextEvidenceOrdinal(ctx context.Context, q *db.Queries, sessionID, kind string) (int, error) {
	kind = strings.TrimSpace(strings.ToLower(kind))
	if kind == "" {
		return 0, fmt.Errorf("session: empty evidence kind")
	}
	next, err := q.NextEvidenceOrdinalForKind(ctx, db.NextEvidenceOrdinalForKindParams{
		SessionID: sessionID,
		Kind:      kind,
	})
	if err != nil {
		return 0, fmt.Errorf("next evidence ordinal: %w", err)
	}
	return int(next), nil
}

func supersedePathsForRecord(ctx context.Context, q *db.Queries, sessionID, newHandle string, rec evidence.Record, live evidence.Ledger) error {
	for _, path := range evidence.DisplayPathsForRecord(rec) {
		for _, oldHandle := range live.ByPath[path] {
			if oldHandle == newHandle {
				continue
			}
			oldRec, ok := live.Handles[oldHandle]
			if !ok || !evidence.SupersedesPathHandle(rec, oldRec) {
				continue
			}
			if err := markSuperseded(ctx, q, sessionID, oldHandle, newHandle); err != nil {
				return err
			}
		}
	}
	return nil
}

// recordCanAffectExternalCustody reports whether a row with (kind, sourceTool, path)
// can establish or replace external file custody in ExternalCustody.
func recordCanAffectExternalCustody(kind, sourceTool, path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "delete", "http_response", "web":
		return true
	case "write":
		return !toolcontract.IsClass(sourceTool, toolcontract.ClassPartialFileChange)
	default:
		return false
	}
}

// loadMetadataLedger reads live custody-relevant record metadata (without body blobs).
func loadMetadataLedger(ctx context.Context, q *db.Queries, sessionID string, roots evidence.CitationRoots) (evidence.Ledger, error) {
	rows, err := q.ListEvidenceRecords(ctx, sessionID)
	if err != nil {
		return evidence.Ledger{}, err
	}
	return buildMetadataLedgerFromRows(rows, roots)
}

func buildMetadataLedgerFromRows(rows []db.ListEvidenceRecordsRow, roots evidence.CitationRoots) (evidence.Ledger, error) {
	var records []evidence.Record
	for _, r := range rows {
		if r.SupersededBy.Valid || !recordCanAffectExternalCustody(r.Kind, r.SourceTool, r.Path) {
			continue
		}
		rec := evidence.Record{
			Handle:     r.Handle,
			Kind:       r.Kind,
			Shape:      r.Shape,
			Fidelity:   r.Fidelity,
			SourceTool: r.SourceTool,
			Path:       r.Path,
			RootID:     r.RootID,
			URL:        r.Url,
			Truncated:  r.Truncated != 0,
			Survey:     r.Survey != 0,
		}
		if err := unmarshalEvidenceLineRanges(r.LineRanges, &rec); err != nil {
			return evidence.Ledger{}, fmt.Errorf("decode metadata for %s: %w", rec.Handle, err)
		}
		if !rec.HasExternalCustody() && !evidence.ReplacesWholeFileCustody(rec) {
			continue
		}
		evidence.StampDisplayKeys(roots, &rec)
		records = append(records, rec)
	}
	return evidence.AssembleLedger(records), nil
}

// nextCustodySeq allocates the next monotonic per-session CustodySeq across all
// custody-candidate rows, failing closed if any custody-candidate row has corrupt metadata.
func nextCustodySeq(ctx context.Context, q *db.Queries, sessionID string) (int, error) {
	rows, err := q.ListEvidenceRecords(ctx, sessionID)
	if err != nil {
		return 0, fmt.Errorf("next custody seq: %w", err)
	}
	custodyCount := 0
	maxSeq := 0
	for _, r := range rows {
		if !recordCanAffectExternalCustody(r.Kind, r.SourceTool, r.Path) {
			continue
		}
		custodyCount++
		var rec evidence.Record
		if err := unmarshalEvidenceLineRanges(r.LineRanges, &rec); err != nil {
			return 0, fmt.Errorf("decode custody metadata for %s: %w", r.Handle, err)
		}
		if s := rec.CustodySeq(); s > maxSeq {
			maxSeq = s
		}
	}
	return nextCustodySeqAfterStagedPrograms(ctx, q, sessionID, max(custodyCount, maxSeq))
}

func nextCustodySeqAfterStagedPrograms(ctx context.Context, q *db.Queries, sessionID string, maxSeq int) (int, error) {
	primary, err := q.MaxPrimaryStagedProgramCustodyStart(ctx, sessionID)
	if err != nil {
		return 0, fmt.Errorf("read staged program custody: %w", err)
	}
	shared, err := q.MaxSharedStagedProgramCustodyStart(ctx, sessionID)
	if err != nil {
		return 0, fmt.Errorf("read shared staged program custody: %w", err)
	}
	if start := max(primary, shared); start > 0 {
		maxSeq = max(maxSeq, int(start)+programCustodyRecordSlots-1)
	}
	return maxSeq + 1, nil
}

// loadCommitLedgers reads live path bindings, custody metadata, and nextCustodySeq in a single query pass.
func loadCommitLedgers(ctx context.Context, q *db.Queries, sessionID string, roots evidence.CitationRoots, incoming evidence.Record, needCustody bool) (evidence.Ledger, evidence.Ledger, int, error) {
	needBindings := evidence.UpdatesFileBindings(incoming)
	needCustodySeq := evidence.ReplacesWholeFileCustody(incoming) && incoming.CustodySeq() == 0
	if !needBindings && !needCustody && !needCustodySeq {
		return evidence.InitLedger(), evidence.InitLedger(), 0, nil
	}
	rows, err := q.ListEvidenceRecords(ctx, sessionID)
	if err != nil {
		return evidence.Ledger{}, evidence.Ledger{}, 0, err
	}
	binding := evidence.ActiveBinding()
	var bindingRecs []evidence.Record
	var custodyRecs []evidence.Record
	custodyCount := 0
	maxSeq := 0
	for _, r := range rows {
		isCustodyCandidate := recordCanAffectExternalCustody(r.Kind, r.SourceTool, r.Path)
		if r.SupersededBy.Valid {
			if needCustodySeq && isCustodyCandidate {
				custodyCount++
				var supRec evidence.Record
				if err := unmarshalEvidenceLineRanges(r.LineRanges, &supRec); err != nil {
					return evidence.Ledger{}, evidence.Ledger{}, 0, fmt.Errorf("decode metadata for %s: %w", r.Handle, err)
				}
				if s := supRec.CustodySeq(); s > maxSeq {
					maxSeq = s
				}
			}
			continue
		}
		wantBinding := needBindings && binding.KindShape(r.Kind) == evidence.ShapeFileRegion
		wantCustody := needCustody && isCustodyCandidate
		wantSeq := needCustodySeq && isCustodyCandidate
		if !wantBinding && !wantCustody && !wantSeq {
			continue
		}
		rec := evidence.Record{
			Handle:     r.Handle,
			Kind:       r.Kind,
			Shape:      r.Shape,
			Fidelity:   r.Fidelity,
			SourceTool: r.SourceTool,
			Path:       r.Path,
			RootID:     r.RootID,
			URL:        r.Url,
			Truncated:  r.Truncated != 0,
			Survey:     r.Survey != 0,
		}
		if err := unmarshalEvidenceLineRanges(r.LineRanges, &rec); err != nil {
			return evidence.Ledger{}, evidence.Ledger{}, 0, fmt.Errorf("decode metadata for %s: %w", rec.Handle, err)
		}
		if wantSeq {
			custodyCount++
			if s := rec.CustodySeq(); s > maxSeq {
				maxSeq = s
			}
		}
		if wantBinding && evidence.SupersedesPathHandle(incoming, rec) {
			stamped := rec
			evidence.StampDisplayKeys(roots, &stamped)
			bindingRecs = append(bindingRecs, stamped)
		}
		if wantCustody && (rec.HasExternalCustody() || evidence.ReplacesWholeFileCustody(rec)) {
			stamped := rec
			evidence.StampDisplayKeys(roots, &stamped)
			custodyRecs = append(custodyRecs, stamped)
		}
	}
	bindings := evidence.InitLedger()
	if needBindings {
		bindings = evidence.AssembleLedger(bindingRecs)
	}
	custody := evidence.InitLedger()
	if needCustody {
		custody = evidence.AssembleLedger(custodyRecs)
	}
	nextSeq := 0
	if needCustodySeq {
		nextSeq, err = nextCustodySeqAfterStagedPrograms(ctx, q, sessionID, max(custodyCount, maxSeq))
		if err != nil {
			return evidence.Ledger{}, evidence.Ledger{}, 0, err
		}
	}
	return bindings, custody, nextSeq, nil
}

// CommitEvidenceToolResult persists the observation and updates file bindings.
func (ev *sqlEvidence) CommitEvidenceToolResult(ctx context.Context, sessionID, projectDir, toolName string, args map[string]any, content string) (string, string, error) {
	return commitEvidenceToolResultSQL(ctx, ev.core, sessionID, projectDir, toolName, args, content, resultSource{})
}

// CommitVisualEvidenceToolResult also stamps the minted handle onto the
// result's stored artifact in the same transaction.
func (ev *sqlEvidence) CommitVisualEvidenceToolResult(ctx context.Context, sessionID, projectDir, toolName string, args map[string]any, content, artifactID string) (string, string, error) {
	return commitEvidenceToolResultSQL(ctx, ev.core, sessionID, projectDir, toolName, args, content, resultSource{artifactID: strings.TrimSpace(artifactID)})
}

// CommitHeldToolResult records what a held call settled with.
func (ev *sqlEvidence) CommitHeldToolResult(ctx context.Context, sessionID, projectDir, toolName string, args map[string]any, content, heldCall string) (string, error) {
	handle, _, err := commitEvidenceToolResultSQL(ctx, ev.core, sessionID, projectDir, toolName, args, content, resultSource{heldCall: heldCall})
	return handle, err
}

// resultSource is what a result has beside its content.
type resultSource struct{ artifactID, heldCall string }

func commitEvidenceToolResultSQL(ctx context.Context, s *sqlCore, sessionID, projectDir, toolName string, args map[string]any, content string, source resultSource) (string, string, error) {
	artifactID := source.artifactID
	if err := ctx.Err(); err != nil {
		return "", content, err
	}
	unlock := s.lockMutation(sessionID)
	defer unlock()
	release := bloblifecycle.AcquirePublication(s.dataDir)
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", content, err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	roots, err := sessionCitationRoots(ctx, qtx, sessionID, projectDir)
	if err != nil {
		return "", content, err
	}
	rec := evidence.BuildEvidenceRecordRooted(roots, toolName, args, content)
	if rec.Kind == "" {
		return "", content, nil
	}
	rec.SourceTool = strings.TrimSpace(toolName)
	rec.ArtifactID, rec.HeldCall = artifactID, source.heldCall
	if artifactID != "" && s.artifacts == nil {
		return "", content, fmt.Errorf("bind %s evidence to artifact %s: artifact records not configured", toolName, artifactID)
	}

	projectID, err := qtx.GetSessionProjectID(ctx, sessionID)
	if err != nil {
		return "", content, fmt.Errorf("resolve evidence record project: %w", err)
	}

	contentPaths := evidence.ContentPathsForRecord(rec)
	needCustody := len(contentPaths) > 0
	live, metaLedger, nextSeq, err := loadCommitLedgers(ctx, qtx, sessionID, roots, rec, needCustody)
	if err != nil {
		return "", content, err
	}
	if nextSeq > 0 {
		rec.SetCustodySeq(nextSeq)
	}
	metaLoaded := needCustody
	if needCustody {
		evidence.ApplyExternalCustody(&rec, evidence.ExternalCustody(metaLedger, contentPaths))
	}
	ordinal, err := nextEvidenceOrdinal(ctx, qtx, sessionID, rec.Kind)
	if err != nil {
		return "", content, err
	}

	patched := content
	var highlightRecs []evidence.Record
	var handle string
	tool := strings.ToLower(strings.TrimSpace(toolName))
	if tool == toolcontract.ToolSummarize {
		handle, patched, highlightRecs = evidenceSummarizeCommit(roots, content, rec, ordinal)
	} else if tool == toolcontract.ToolCapturePage && len(evidence.CaptureFrameHighlightRecords(content)) > 0 {
		handle, patched, highlightRecs = evidenceCaptureFilmstripCommit(content, rec, ordinal)
	} else {
		handle = evidence.FormatHandle(rec.Kind, ordinal)
		if _, mints := highlightMinters[tool]; mints {
			ordinalCursor := map[string]int{rec.Kind: ordinal}
			nextOrdinal := func(kind string) int {
				ordinalCursor[kind]++
				return ordinalCursor[kind]
			}
			patched, highlightRecs = mintToolHighlightRecords(roots, toolName, content, nextOrdinal)
		}
	}
	rec.Handle = handle
	if len(highlightRecs) > 0 {
		if !metaLoaded {
			metaLedger, err = loadMetadataLedger(ctx, qtx, sessionID, roots)
			if err != nil {
				return "", content, err
			}
		}
		for i := range highlightRecs {
			highlightRecs[i].MintedWith, highlightRecs[i].HeldCall = handle, source.heldCall
			evidence.StampDisplayKeys(roots, &highlightRecs[i])
			hPaths := evidence.ContentPathsForRecord(highlightRecs[i])
			if len(hPaths) == 0 && highlightRecs[i].Path != "" {
				hPaths = evidence.DisplayPathsForRecord(highlightRecs[i])
			}
			evidence.ApplyExternalCustody(&highlightRecs[i], evidence.ExternalCustody(metaLedger, hPaths))
		}
	}

	if err := supersedePathsForRecord(ctx, qtx, sessionID, handle, rec, live); err != nil {
		return "", content, err
	}
	stored := rec
	if source.heldCall != "" {
		// No message keeps this result, so its record does.
		stored = rec.WithResult(patched)
	}
	inserted, err := writeEvidenceRecord(ctx, qtx, s.dataDir, sessionID, projectID, stored)
	if err != nil {
		return "", content, err
	}
	if inserted {
		bumpUntrusted(s, sessionID, rec)
		bumpSecretExposure(s, sessionID, rec)
	}

	for _, hrec := range highlightRecs {
		hin, err := writeEvidenceRecord(ctx, qtx, s.dataDir, sessionID, projectID, hrec)
		if err != nil {
			return "", content, err
		}
		if hin {
			bumpUntrusted(s, sessionID, hrec)
			bumpSecretExposure(s, sessionID, hrec)
		}
	}
	if tool == toolcontract.ToolRead {
		if marker, ok := secretExposureReadRecord(evidencePathArg(args)); ok {
			inserted, err := writeEvidenceRecord(ctx, qtx, s.dataDir, sessionID, projectID, marker)
			if err != nil {
				return "", content, err
			}
			if inserted {
				bumpSecretExposure(s, sessionID, marker)
			}
		}
	}

	if artifactID != "" {
		if err := s.artifacts.BindEvidenceHandleTx(ctx, tx, projectID, artifactID, handle); err != nil {
			return "", content, err
		}
	}

	if err := tx.Commit(); err != nil {
		return "", content, err
	}
	if artifactID != "" {
		s.artifacts.EvidenceHandleBound(ctx, artifactID, handle)
	}
	return handle, patched, nil
}
