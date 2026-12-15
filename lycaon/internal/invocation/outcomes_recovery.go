package invocation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/pkg/api"
)

// ListCompletedBoundWithoutResult lists settled completed invocations that have
// a private bound outcome (held_state=”) and no transcript tool-result row yet.
func (s *OutcomeStore) ListCompletedBoundWithoutResult(ctx context.Context, sessionID string) ([]UnansweredBoundOutcome, error) {
	if s == nil || s.queries == nil {
		return nil, nil
	}
	if strings.TrimSpace(sessionID) != "" {
		rows, err := s.queries.ListSessionCompletedBoundOutcomesWithoutResult(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		out := make([]UnansweredBoundOutcome, 0, len(rows))
		for _, r := range rows {
			item, err := unansweredBoundFromSessionRow(r)
			if err != nil {
				return nil, err
			}
			out = append(out, item)
		}
		return out, nil
	}
	rows, err := s.queries.ListCompletedBoundOutcomesWithoutResult(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]UnansweredBoundOutcome, 0, len(rows))
	for _, r := range rows {
		item, err := unansweredBoundFromGlobalRow(r)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

// LoadUnansweredBody verifies stored outcome binding against the trusted
// receipt, enforces current view authority, and returns the verified screened
// bytes for scoped recovery, honoring CT07 export non-inlining and fail-closed integrity.
func (s *OutcomeStore) LoadUnansweredBody(ctx context.Context, item UnansweredBoundOutcome, auth OutcomeAuthorizer) (*LoadedOutcome, error) {
	if s == nil {
		return nil, ErrOutcomeUnavailable
	}
	if auth == nil {
		return nil, fmt.Errorf("%w: recovery authorizer required", ErrOutcomeUnauthorized)
	}
	stored := item.Outcome.Tuple
	expectedTarget := stored.TargetHandle
	if isOutputView(stored.ViewName) {
		origTarget, origOK := verifyOriginalCallTarget(item.Receipt.Tool, item.Receipt.ArgsDigest, stored.ViewName, item.OriginalArgsJSON)
		storedTarget, attrOK := parseValidTargetHandleFromAttribution(item.Outcome.AttributionJSON, stored.ViewName)
		if !origOK || !attrOK || storedTarget != origTarget {
			return nil, fmt.Errorf("%w: recovery target binding mismatch for receipt %q", ErrOutcomeUnavailable, item.Receipt.ID)
		}
		stored.TargetHandle = storedTarget
		expectedTarget = origTarget
	}
	receiptTuple := OutcomeTuple{
		ReceiptID:          item.Receipt.ID,
		SessionID:          item.SessionID,
		ProjectID:          item.ProjectID,
		AssistantMessageID: item.AssistantMessageID,
		ToolCallID:         item.Receipt.ToolCallID,
		ToolName:           item.Receipt.Tool,
		ViewName:           stored.ViewName,
		ArgsDigest:         item.Receipt.ArgsDigest,
		TargetHandle:       expectedTarget,
	}
	if stored != receiptTuple || stored.Validate() != nil {
		return nil, fmt.Errorf("%w: stored outcome binding mismatch for receipt %q", ErrOutcomeUnavailable, item.Receipt.ID)
	}
	if err := auth(ctx, stored); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOutcomeUnauthorized, err)
	}
	row := db.InvocationOutcomes{
		ReceiptID:          stored.ReceiptID,
		SessionID:          stored.SessionID,
		ProjectID:          stored.ProjectID,
		AssistantMessageID: stored.AssistantMessageID,
		ToolCallID:         stored.ToolCallID,
		ToolName:           stored.ToolName,
		ViewName:           stored.ViewName,
		ArgsDigest:         stored.ArgsDigest,
		HeldHandle:         item.Outcome.HeldHandle,
		HeldState:          item.Outcome.HeldState,
		Outcome:            string(item.Outcome.Outcome),
		BlobRelPath:        item.BlobRelPath,
		BlobSha256:         item.BlobSHA256,
		RetainedBytes:      item.RetainedBytes,
		FactsJson:          item.Outcome.FactsJSON,
		AttributionJson:    item.Outcome.AttributionJSON,
		ContinuationJson:   item.Outcome.ContinuationJSON,
		ExportStatus:       item.Outcome.Export.Status,
		ExportRelPath:      item.Outcome.Export.RelPath,
		ExportSha256:       item.Outcome.Export.SHA256,
		ExportBytes:        item.Outcome.Export.Bytes,
		ExportErrorCode:    item.Outcome.Export.ErrorCode,
		ExportMetaJson:     item.Outcome.Export.MetaJSON,
	}
	return s.hydrateRow(ctx, row)
}

// PruneSessionOutcomes enforces the bounded per-session retention cap by
// deleting oldest rows and unlinking unreferenced private blobs.
func (s *OutcomeStore) PruneSessionOutcomes(ctx context.Context, sessionID string) error {
	if s == nil || s.queries == nil || s.maxSessionBytes <= 0 {
		return nil
	}
	rows, err := s.queries.ListSessionInvocationOutcomesOldest(ctx, sessionID)
	if err != nil {
		return err
	}
	var total int64
	for _, r := range rows {
		total += r.RetainedBytes
	}
	for _, r := range rows {
		if total <= s.maxSessionBytes {
			break
		}
		if err := s.queries.DeleteInvocationOutcome(ctx, db.DeleteInvocationOutcomeParams{
			ReceiptID: r.ReceiptID, SessionID: sessionID,
		}); err != nil {
			return err
		}
		total -= r.RetainedBytes
		if r.BlobRelPath != "" {
			s.unlinkIfUnreferenced(ctx, r.ProjectID, r.BlobRelPath)
		}
	}
	return nil
}

// CleanupOrphanBlobs removes private invocation_outcomes blob files in
// projectID that are no longer referenced by any database row. Uses exclusive
// bloblifecycle protection (never RLock) and rooted removal on canonical paths.
func (s *OutcomeStore) CleanupOrphanBlobs(ctx context.Context, projectID string) (int, error) {
	if s == nil || s.queries == nil || strings.TrimSpace(s.dataDir) == "" || strings.TrimSpace(projectID) == "" {
		return 0, nil
	}
	lifecycle := bloblifecycle.ForDevice(s.dataDir)
	lifecycle.Lock()
	defer lifecycle.Unlock()

	hostDir := project.HostDataDir(s.dataDir, projectID)
	rootDir := filepath.Join(hostDir, outcomeBlobPrefix)
	if _, err := os.Stat(rootDir); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	fsRoot, err := os.OpenRoot(hostDir)
	if err != nil {
		return 0, err
	}
	defer func() { _ = fsRoot.Close() }()

	removed := 0
	err = filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(hostDir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !isCanonicalOutcomeBlobRelPath(rel) {
			return nil
		}
		count, err := s.queries.CountMessageSpillRefsByPath(ctx, db.CountMessageSpillRefsByPathParams{
			TargetProjectID: projectID, TargetRelPath: rel,
		})
		if err != nil {
			return err
		}
		if count == 0 {
			if rmErr := fsRoot.Remove(rel); rmErr == nil {
				removed++
			}
		}
		return nil
	})
	return removed, err
}

func (s *OutcomeStore) writePrivateBlobLocked(ctx context.Context, projectID string, data []byte) (relPath, shaHex string, retained int64, err error) {
	if int64(len(data)) > s.maxRecordBytes {
		return "", "", 0, fmt.Errorf("outcome exceeds max record bytes (%d > %d)", len(data), s.maxRecordBytes)
	}
	if strings.TrimSpace(s.dataDir) == "" {
		return "", "", 0, fmt.Errorf("outcome store data directory is not configured")
	}
	if err := ctx.Err(); err != nil {
		return "", "", 0, err
	}
	sum := sha256.Sum256(data)
	shaHex = hex.EncodeToString(sum[:])
	relPath = outcomeBlobPrefix + "/" + shaHex[:2] + "/" + shaHex + ".bin"

	hostDir, err := project.EnsureHostDataDir(s.dataDir, projectID)
	if err != nil {
		return "", "", 0, err
	}
	if _, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: hostDir, Rel: relPath},
		Source:   bytes.NewReader(data),
		Mode:     0o600,
		DirMode:  0o700,
		BeforeCommit: func(fseffect.Target, fseffect.Result) error {
			return ctx.Err()
		},
	}); err != nil {
		return "", "", 0, err
	}
	return relPath, shaHex, int64(len(data)), nil
}

func isCanonicalOutcomeBlobRelPath(rel string) bool {
	parts := strings.Split(rel, "/")
	if len(parts) != 3 || parts[0] != outcomeBlobPrefix {
		return false
	}
	if len(parts[1]) != 2 || !strings.HasSuffix(parts[2], ".bin") {
		return false
	}
	digest := strings.TrimSuffix(parts[2], ".bin")
	if len(digest) != 64 || digest[:2] != parts[1] {
		return false
	}
	for i := 0; i < len(digest); i++ {
		c := digest[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (s *OutcomeStore) hydrateRow(ctx context.Context, row db.InvocationOutcomes) (*LoadedOutcome, error) {
	rec := OutcomeRecord{
		Tuple:            tupleFromOutcomeRow(row),
		HeldHandle:       row.HeldHandle,
		HeldState:        row.HeldState,
		Outcome:          api.ToolResultOutcome(row.Outcome),
		FactsJSON:        row.FactsJson,
		AttributionJSON:  row.AttributionJson,
		ContinuationJSON: row.ContinuationJson,
		Export: OutcomeExport{
			Status:    row.ExportStatus,
			RelPath:   row.ExportRelPath,
			SHA256:    row.ExportSha256,
			Bytes:     row.ExportBytes,
			ErrorCode: row.ExportErrorCode,
			MetaJSON:  row.ExportMetaJson,
		},
	}
	// Successful CT07 export: never inline the exported body or recreate a missing file.
	if rec.Export.Status == "succeeded" {
		return &LoadedOutcome{
			Record:        rec,
			Body:          nil,
			RetainedBytes: row.RetainedBytes,
			BlobSHA256:    row.BlobSha256,
		}, nil
	}
	if !isCanonicalOutcomeBlobRelPath(row.BlobRelPath) || len(row.BlobSha256) != 64 {
		return nil, fmt.Errorf("%w: no canonical durable blob bound for receipt %q", ErrOutcomeUnavailable, row.ReceiptID)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fsRoot, err := os.OpenRoot(project.HostDataDir(s.dataDir, row.ProjectID))
	if err != nil {
		return nil, fmt.Errorf("%w: open project blob root: %w", ErrOutcomeUnavailable, err)
	}
	defer func() { _ = fsRoot.Close() }()
	f, err := fsRoot.Open(row.BlobRelPath)
	if err != nil {
		return nil, fmt.Errorf("%w: open blob: %w", ErrOutcomeUnavailable, err)
	}
	defer func() { _ = f.Close() }()
	body, err := io.ReadAll(io.LimitReader(f, s.maxRecordBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read blob: %w", ErrOutcomeUnavailable, err)
	}
	if int64(len(body)) != row.RetainedBytes {
		return nil, fmt.Errorf("%w: blob size mismatch (%d != %d)", ErrOutcomeUnavailable, len(body), row.RetainedBytes)
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != row.BlobSha256 {
		return nil, fmt.Errorf("%w: blob sha256 mismatch", ErrOutcomeUnavailable)
	}
	return &LoadedOutcome{
		Record:        rec,
		Body:          body,
		RetainedBytes: row.RetainedBytes,
		BlobSHA256:    row.BlobSha256,
	}, nil
}

func (s *OutcomeStore) unlinkIfUnreferenced(ctx context.Context, projectID, relPath string) {
	if strings.TrimSpace(s.dataDir) == "" || !isCanonicalOutcomeBlobRelPath(relPath) {
		return
	}
	lifecycle := bloblifecycle.ForDevice(s.dataDir)
	lifecycle.Lock()
	defer lifecycle.Unlock()

	count, err := s.queries.CountMessageSpillRefsByPath(ctx, db.CountMessageSpillRefsByPathParams{
		TargetProjectID: projectID, TargetRelPath: relPath,
	})
	if err != nil || count > 0 {
		return
	}
	fsRoot, err := os.OpenRoot(project.HostDataDir(s.dataDir, projectID))
	if err != nil {
		return
	}
	defer func() { _ = fsRoot.Close() }()
	_ = fsRoot.Remove(relPath)
}

func upsertOutcomeRow(ctx context.Context, q *db.Queries, rec OutcomeRecord, blobRel, blobSHA string, retained int64, nowStr string) error {
	outcome := string(rec.Outcome)
	if outcome == "" {
		outcome = string(api.ToolResultOutcomeCompleted)
	}
	return q.UpsertInvocationOutcome(ctx, db.UpsertInvocationOutcomeParams{
		ReceiptID:          rec.Tuple.ReceiptID,
		SessionID:          rec.Tuple.SessionID,
		ProjectID:          rec.Tuple.ProjectID,
		AssistantMessageID: rec.Tuple.AssistantMessageID,
		ToolCallID:         rec.Tuple.ToolCallID,
		ToolName:           rec.Tuple.ToolName,
		ViewName:           rec.Tuple.ViewName,
		ArgsDigest:         rec.Tuple.ArgsDigest,
		HeldHandle:         rec.HeldHandle,
		HeldState:          rec.HeldState,
		Outcome:            outcome,
		BlobRelPath:        blobRel,
		BlobSha256:         blobSHA,
		RetainedBytes:      retained,
		FactsJson:          rec.FactsJSON,
		AttributionJson:    rec.AttributionJSON,
		ContinuationJson:   rec.ContinuationJSON,
		ExportStatus:       rec.Export.Status,
		ExportRelPath:      rec.Export.RelPath,
		ExportSha256:       rec.Export.SHA256,
		ExportBytes:        rec.Export.Bytes,
		ExportErrorCode:    rec.Export.ErrorCode,
		ExportMetaJson:     rec.Export.MetaJSON,
		CreatedAt:          nowStr,
		UpdatedAt:          nowStr,
	})
}

func tupleFromOutcomeRow(row db.InvocationOutcomes) OutcomeTuple {
	return OutcomeTuple{
		ReceiptID:          row.ReceiptID,
		SessionID:          row.SessionID,
		ProjectID:          row.ProjectID,
		AssistantMessageID: row.AssistantMessageID,
		ToolCallID:         row.ToolCallID,
		ToolName:           row.ToolName,
		ViewName:           row.ViewName,
		ArgsDigest:         row.ArgsDigest,
		TargetHandle:       extractTargetHandleFromAttribution(row.AttributionJson),
	}
}

func verifyOriginalCallTarget(toolName, argsDigest, viewName, originalArgsJSON string) (string, bool) {
	if strings.TrimSpace(originalArgsJSON) == "" || strings.TrimSpace(argsDigest) == "" {
		return "", false
	}
	dec := json.NewDecoder(strings.NewReader(originalArgsJSON))
	dec.UseNumber()
	var args map[string]any
	if err := dec.Decode(&args); err != nil || args == nil {
		return "", false
	}
	gotDigest, err := ToolArgsDigest(toolName, args)
	if err != nil || gotDigest != argsDigest {
		return "", false
	}
	recMap, ok := args["record"].(map[string]any)
	if !ok {
		return "", false
	}
	view, _ := recMap["view"].(string)
	if view != viewName {
		return "", false
	}
	params, ok := recMap["params"].(map[string]any)
	if !ok {
		return "", false
	}
	switch viewName {
	case "job.output":
		h, _ := params["handle"].(string)
		h = strings.TrimSpace(h)
		return h, h != ""
	case "terminal.output":
		id, _ := params["id"].(string)
		id = strings.TrimSpace(id)
		return id, id != ""
	default:
		return "", false
	}
}

func isOutputView(viewName string) bool {
	return viewName == "job.output" || viewName == "terminal.output"
}

func marshalTargetAttribution(viewName, targetHandle string) (string, error) {
	if !isOutputView(viewName) && strings.TrimSpace(targetHandle) == "" {
		return "", nil
	}
	raw, err := json.Marshal(map[string]any{
		"view":          viewName,
		"target_handle": strings.TrimSpace(targetHandle),
	})
	if err != nil {
		return "", fmt.Errorf("encode target attribution: %w", err)
	}
	return string(raw), nil
}

func parseValidTargetHandleFromAttribution(raw, expectedView string) (string, bool) {
	if strings.TrimSpace(raw) == "" {
		return "", false
	}
	var attr struct {
		View         string `json:"view"`
		TargetHandle string `json:"target_handle"`
	}
	if err := json.Unmarshal([]byte(raw), &attr); err != nil {
		return "", false
	}
	target := strings.TrimSpace(attr.TargetHandle)
	if target == "" {
		return "", false
	}
	if expectedView != "" && strings.TrimSpace(attr.View) != expectedView {
		return "", false
	}
	return target, true
}

func extractTargetHandleFromAttribution(raw string) string {
	target, ok := parseValidTargetHandleFromAttribution(raw, "")
	if !ok {
		return ""
	}
	return target
}

func unansweredBoundFromGlobalRow(r db.ListCompletedBoundOutcomesWithoutResultRow) (UnansweredBoundOutcome, error) {
	rec, err := receiptFromRow(db.InvocationReceipts{
		ID: r.ID, ProjectID: r.ProjectID, SessionID: r.SessionID,
		AssistantMessageID: r.AssistantMessageID, ToolCallID: r.ToolCallID, ToolName: r.ToolName,
		ContractDigest: r.ContractDigest, ArgsDigest: r.ArgsDigest, Owner: r.Owner,
		Lifecycle: r.Lifecycle, Reversibility: r.Reversibility, EvidencePolicy: r.EvidencePolicy,
		RecoveryPolicy: r.RecoveryPolicy, Status: r.Status, Invoked: r.Invoked,
		EvidenceKind: r.EvidenceKind, EvidenceRef: r.EvidenceRef, OwnerRef: r.OwnerRef,
		SourceRevision: r.SourceRevision, SourceRootDigest: r.SourceRootDigest, SourceVerdict: r.SourceVerdict,
		IsolationCode: r.IsolationCode, IsolationDisposition: r.IsolationDisposition,
		FailureCode: r.FailureCode, FailureClass: r.FailureClass, FailureRetryable: r.FailureRetryable,
		FailureOwnerRef: r.FailureOwnerRef, StartedAt: r.StartedAt, SettledAt: r.SettledAt,
	})
	if err != nil {
		return UnansweredBoundOutcome{}, err
	}
	return UnansweredBoundOutcome{
		SessionID:          r.SessionID,
		ProjectID:          r.ProjectID,
		AssistantMessageID: r.AssistantMessageID.String,
		OriginalArgsJSON:   r.OriginalArgsJson,
		Receipt:            *rec,
		BlobRelPath:        r.BlobRelPath,
		BlobSHA256:         r.BlobSha256,
		RetainedBytes:      r.RetainedBytes,
		Outcome: OutcomeRecord{
			Tuple: OutcomeTuple{
				ReceiptID: r.ID, SessionID: r.OutcomeSessionID, ProjectID: r.OutcomeProjectID,
				AssistantMessageID: r.OutcomeAssistantMessageID, ToolCallID: r.OutcomeToolCallID,
				ToolName: r.OutcomeToolName, ViewName: r.ViewName, ArgsDigest: r.OutcomeArgsDigest,
				TargetHandle: extractTargetHandleFromAttribution(r.AttributionJson),
			},
			HeldHandle: r.HeldHandle, HeldState: r.HeldState, Outcome: api.ToolResultOutcome(r.OutcomeKind),
			FactsJSON: r.FactsJson, AttributionJSON: r.AttributionJson, ContinuationJSON: r.ContinuationJson,
			Export: OutcomeExport{
				Status: r.ExportStatus, RelPath: r.ExportRelPath, SHA256: r.ExportSha256,
				Bytes: r.ExportBytes, ErrorCode: r.ExportErrorCode, MetaJSON: r.ExportMetaJson,
			},
		},
	}, nil
}

func unansweredBoundFromSessionRow(r db.ListSessionCompletedBoundOutcomesWithoutResultRow) (UnansweredBoundOutcome, error) {
	return unansweredBoundFromGlobalRow(db.ListCompletedBoundOutcomesWithoutResultRow(r))
}
