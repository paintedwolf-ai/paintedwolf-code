package invocation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	// OutcomeUnavailableCode is the structured error code surfaced when durable
	// outcome storage fails or a bound blob is missing/corrupt on replay/recovery.
	OutcomeUnavailableCode = "INVOCATION_OUTCOME_UNAVAILABLE"

	// DefaultMaxOutcomeRecordBytes bounds one persisted screened invocation outcome.
	DefaultMaxOutcomeRecordBytes int64 = 4 << 20
	// DefaultMaxOutcomeSessionBytes bounds total persisted outcome bytes per session.
	DefaultMaxOutcomeSessionBytes int64 = 16 << 20

	outcomeBlobPrefix = "invocation_outcomes"
)

var (
	// ErrOutcomeNotFound means no private outcome row matched the exact tuple.
	ErrOutcomeNotFound = errors.New("invocation outcome not found")
	// ErrOutcomeUnauthorized means current authority checks denied retrieval.
	ErrOutcomeUnauthorized = errors.New("invocation outcome unauthorized")
	// ErrOutcomePending means the held invocation has not settled yet.
	ErrOutcomePending = errors.New("invocation outcome pending async settlement")
	// ErrOutcomeUnavailable means durable outcome bytes were lost or corrupted.
	ErrOutcomeUnavailable = errors.New("invocation outcome unavailable")
)

// OutcomeTuple is the full trusted identity required to bind or retrieve a
// private invocation outcome. Lookup never falls back to tool_call_id alone.
type OutcomeTuple struct {
	ReceiptID          string
	SessionID          string
	ProjectID          string
	AssistantMessageID string
	ToolCallID         string
	ToolName           string
	ViewName           string
	ArgsDigest         string
	TargetHandle       string
}

// Validate checks that every required trusted tuple field is present.
func (t OutcomeTuple) Validate() error {
	if strings.TrimSpace(t.ReceiptID) == "" ||
		strings.TrimSpace(t.SessionID) == "" ||
		strings.TrimSpace(t.ProjectID) == "" ||
		strings.TrimSpace(t.AssistantMessageID) == "" ||
		strings.TrimSpace(t.ToolCallID) == "" ||
		strings.TrimSpace(t.ToolName) == "" ||
		strings.TrimSpace(t.ArgsDigest) == "" {
		return fmt.Errorf("incomplete invocation outcome tuple")
	}
	return nil
}

// OutcomeExport records CT07 final export state alongside the original outcome.
type OutcomeExport struct {
	Status    string // "", "succeeded", "failed"
	RelPath   string
	SHA256    string
	Bytes     int64
	ErrorCode string
	MetaJSON  string
}

// OutcomeRecord carries the typed metadata bound to a private outcome blob.
type OutcomeRecord struct {
	Tuple            OutcomeTuple
	HeldHandle       string
	HeldState        string // "", "pending", "settled"
	Outcome          api.ToolResultOutcome
	FactsJSON        string
	AttributionJSON  string
	ContinuationJSON string
	Export           OutcomeExport
}

// LoadedOutcome is a verified private outcome returned on replay or recovery.
// When Export.Status == "succeeded", Body is nil so the exported payload is
// never inlined or re-materialized on replay.
type LoadedOutcome struct {
	Record        OutcomeRecord
	Body          []byte
	RetainedBytes int64
	BlobSHA256    string
}

// UnansweredBoundOutcome joins a settled completed invocation receipt with its
// private bound outcome for scoped transcript recovery.
type UnansweredBoundOutcome struct {
	SessionID          string
	ProjectID          string
	AssistantMessageID string
	OriginalArgsJSON   string
	Receipt            api.InvocationReceipt
	Outcome            OutcomeRecord
	BlobRelPath        string
	BlobSHA256         string
	RetainedBytes      int64
}

// OccurrenceKey identifies one specific model tool-call occurrence before or
// across receipt creation (full trusted tuple minus receipt_id).
type OccurrenceKey struct {
	SessionID          string
	ProjectID          string
	AssistantMessageID string
	ToolCallID         string
	ToolName           string
	ViewName           string
	ArgsDigest         string
	TargetHandle       string
}

// Validate checks that every required occurrence field is present.
func (k OccurrenceKey) Validate() error {
	if strings.TrimSpace(k.SessionID) == "" ||
		strings.TrimSpace(k.ProjectID) == "" ||
		strings.TrimSpace(k.AssistantMessageID) == "" ||
		strings.TrimSpace(k.ToolCallID) == "" ||
		strings.TrimSpace(k.ToolName) == "" ||
		strings.TrimSpace(k.ArgsDigest) == "" {
		return fmt.Errorf("incomplete invocation occurrence key")
	}
	return nil
}

// OutcomeAuthorizer checks current session, project, worker, and turn reach
// authority before any private invocation outcome is returned.
type OutcomeAuthorizer func(ctx context.Context, tuple OutcomeTuple) error

type inflightOutcome struct {
	done    chan struct{}
	res     *LoadedOutcome
	receipt *api.InvocationReceipt
	err     error
}

// OutcomeStore manages private durable screened invocation outcomes in SQLite
// (invocation_outcomes) + private project blobstore, strictly separate from
// @output/ session_output_views.
//
// Non-atomic crash windows:
//  1. A crash between writing the private blob file and committing the SQLite
//     transaction leaves an unreferenced blob file; CleanupOrphanBlobs reclaims it.
//  2. A crash between a consuming reader side effect (such as PTY cursor advance
//     or refusal/exit claim) and SQLite commit leaves invocation_receipts in
//     status='running'; startup InterruptRunning settles it as interrupted and
//     never silently re-dispatches the consuming reader.
type OutcomeStore struct {
	database        db.Handle
	queries         *db.Queries
	dataDir         string
	maxRecordBytes  int64
	maxSessionBytes int64
	beforeCommit    func()

	inflightMu   sync.Mutex
	inflight     map[OutcomeTuple]*inflightOutcome
	inflightOccs map[OccurrenceKey]*inflightOutcome
}

// SetBeforeCommitHook installs a test-only synchronization hook invoked after
// private blob publication and before SQLite commit while holding publication lock.
func (s *OutcomeStore) SetBeforeCommitHook(fn func()) {
	if s != nil {
		s.beforeCommit = fn
	}
}

// NewOutcomeStore constructs a bounded private outcome store.
func NewOutcomeStore(database db.Handle, dataDir string) *OutcomeStore {
	if database == nil {
		return nil
	}
	return &OutcomeStore{
		database:        database,
		queries:         db.New(database),
		dataDir:         dataDir,
		maxRecordBytes:  DefaultMaxOutcomeRecordBytes,
		maxSessionBytes: DefaultMaxOutcomeSessionBytes,
		inflight:        make(map[OutcomeTuple]*inflightOutcome),
		inflightOccs:    make(map[OccurrenceKey]*inflightOutcome),
	}
}

// SetLimits overrides per-record and per-session retention bounds (used in tests).
func (s *OutcomeStore) SetLimits(maxRecordBytes, maxSessionBytes int64) {
	if s == nil {
		return
	}
	if maxRecordBytes > 0 {
		s.maxRecordBytes = maxRecordBytes
	}
	if maxSessionBytes > 0 {
		s.maxSessionBytes = maxSessionBytes
	}
}

// SettleWithOutcome atomically settles the invocation receipt and binds its
// private durable screened outcome in one SQLite transaction. If writing the
// private blob fails after reader consumption, it persists an explicit
// fail-closed unavailable marker so replay/recovery never re-dispatches.
func (s *OutcomeStore) SettleWithOutcome(
	ctx context.Context,
	recorder *SQLRecorder,
	settlement Settlement,
	rec OutcomeRecord,
	screenedBytes []byte,
) (*api.InvocationReceipt, error) {
	if s == nil || s.queries == nil || recorder == nil || recorder.queries == nil {
		return nil, fmt.Errorf("invocation outcome store is not configured")
	}
	if err := rec.Tuple.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(rec.AttributionJSON) == "" && isOutputView(rec.Tuple.ViewName) && strings.TrimSpace(rec.Tuple.TargetHandle) != "" {
		attrJSON, err := marshalTargetAttribution(rec.Tuple.ViewName, rec.Tuple.TargetHandle)
		if err != nil {
			return nil, err
		}
		rec.AttributionJSON = attrJSON
	}
	if violation := validateSettlement(settlement); violation != nil {
		return nil, recorder.refuseSettlement(ctx, rec.Tuple.ReceiptID, settlement.Invoked, violation)
	}

	// Hold publication RLock from before blob write through SQLite commit so
	// exclusive CleanupOrphanBlobs / PruneSessionOutcomes cannot unlink a
	// newly written same-digest blob before its SQL reference commits.
	releasePub := bloblifecycle.AcquirePublication(s.dataDir)
	blobRel, blobSHA, retained, storageErr := s.writePrivateBlobLocked(ctx, rec.Tuple.ProjectID, screenedBytes)
	if storageErr != nil {
		// Fail closed: persist an explicit unavailable outcome without blob bytes
		// so replay/recovery surfaces ErrOutcomeUnavailable instead of re-dispatching.
		rec.Outcome = api.ToolResultOutcomeError
		rec.FactsJSON = `{"outcome":"error","codes":["` + OutcomeUnavailableCode + `"]}`
		blobRel, blobSHA, retained = "", "", 0
	}

	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)
	invoked := int64(0)
	if settlement.Invoked {
		invoked = 1
	}
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		releasePub()
		return nil, fmt.Errorf("settle with outcome: begin tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			releasePub()
		}
	}()
	qtx := s.queries.WithTx(tx)

	rows, err := qtx.SettleInvocationReceipt(ctx, db.SettleInvocationReceiptParams{
		Status: string(settlement.Status), Invoked: invoked, EvidenceKind: settlement.EvidenceKind,
		EvidenceRef: settlement.EvidenceRef, OwnerRef: settlement.OwnerRef,
		FailureCode: failureCode(settlement.Failure), FailureClass: failureClass(settlement.Failure),
		FailureRetryable: failureRetryable(settlement.Failure), FailureOwnerRef: failureOwnerRef(settlement.Failure),
		IsolationCode: isolationCode(settlement.Isolation), IsolationDisposition: isolationDisposition(settlement.Isolation),
		SourceRevision: settlement.SourceRevision, SourceRootDigest: settlement.SourceRootDigest,
		SourceVerdict: settlement.SourceVerdict,
		SettledAt:     nullableString(nowStr), ID: rec.Tuple.ReceiptID,
	})
	if err != nil {
		return nil, fmt.Errorf("settle invocation receipt: %w", err)
	}
	if rows != 1 {
		return nil, &SettlementRefusedError{ReceiptID: rec.Tuple.ReceiptID, Violation: fmt.Errorf("%w: %q", errReceiptNotRunning, rec.Tuple.ReceiptID)}
	}
	if err := upsertOutcomeRow(ctx, qtx, rec, blobRel, blobSHA, retained, nowStr); err != nil {
		return nil, err
	}
	row, err := qtx.GetInvocationReceipt(ctx, rec.Tuple.ReceiptID)
	if err != nil {
		return nil, fmt.Errorf("load settled invocation receipt: %w", err)
	}
	receipt, err := receiptFromRow(row)
	if err != nil {
		return nil, err
	}
	if s.beforeCommit != nil {
		s.beforeCommit()
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit settlement and outcome: %w", err)
	}
	committed = true
	releasePub()
	// Prune outside publication RLock so unlinkIfUnreferenced can acquire exclusive Lock without upgrade.
	_ = s.PruneSessionOutcomes(ctx, rec.Tuple.SessionID)
	if storageErr != nil {
		return receipt, fmt.Errorf("%w: %w", ErrOutcomeUnavailable, storageErr)
	}
	return receipt, nil
}

// MarkHeldPending records a held invocation handle as pending (not final delivery),
// binding the validated target handle attribution for the entire held lifetime.
// Monotonic: ON CONFLICT(receipt_id) DO NOTHING ensures a late pending mark can
// never overwrite an already-settled outcome row or blob reference.
func (s *OutcomeStore) MarkHeldPending(ctx context.Context, tuple OutcomeTuple, heldHandle string) error {
	if s == nil || s.queries == nil {
		return fmt.Errorf("invocation outcome store is not configured")
	}
	if err := tuple.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(heldHandle) == "" {
		return fmt.Errorf("held handle is required")
	}
	if isOutputView(tuple.ViewName) && strings.TrimSpace(tuple.TargetHandle) == "" {
		return fmt.Errorf("target handle is required for output view %q", tuple.ViewName)
	}
	attrJSON, err := marshalTargetAttribution(tuple.ViewName, tuple.TargetHandle)
	if err != nil {
		return err
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	return s.queries.MarkInvocationOutcomeHeldPending(ctx, db.MarkInvocationOutcomeHeldPendingParams{
		ReceiptID:          tuple.ReceiptID,
		SessionID:          tuple.SessionID,
		ProjectID:          tuple.ProjectID,
		AssistantMessageID: tuple.AssistantMessageID,
		ToolCallID:         tuple.ToolCallID,
		ToolName:           tuple.ToolName,
		ViewName:           tuple.ViewName,
		ArgsDigest:         tuple.ArgsDigest,
		HeldHandle:         heldHandle,
		AttributionJson:    attrJSON,
		CreatedAt:          nowStr,
		UpdatedAt:          nowStr,
	})
}

// LookupByOccurrence resolves an already-persisted outcome and receipt for one
// exact occurrence BEFORE issuing a new SQLRecorder.Begin, enforcing target
// binding and current authority on the stored full tuple and preserving the
// existing receipt on denial or unavailability.
func (s *OutcomeStore) LookupByOccurrence(ctx context.Context, key OccurrenceKey, auth OutcomeAuthorizer) (*LoadedOutcome, *api.InvocationReceipt, error) {
	if s == nil || s.queries == nil {
		return nil, nil, fmt.Errorf("invocation outcome store is not configured")
	}
	if err := key.Validate(); err != nil {
		return nil, nil, err
	}
	if auth == nil {
		return nil, nil, fmt.Errorf("%w: authorizer required", ErrOutcomeUnauthorized)
	}
	row, err := s.queries.GetInvocationOutcomeByOccurrence(ctx, db.GetInvocationOutcomeByOccurrenceParams{
		SessionID:          key.SessionID,
		ProjectID:          key.ProjectID,
		AssistantMessageID: key.AssistantMessageID,
		ToolCallID:         key.ToolCallID,
		ToolName:           key.ToolName,
		ViewName:           key.ViewName,
		ArgsDigest:         key.ArgsDigest,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrOutcomeNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("lookup invocation outcome by occurrence: %w", err)
	}
	rec, err := receiptFromRow(db.InvocationReceipts{
		ID: row.ID, ProjectID: row.ProjectID, SessionID: row.SessionID,
		AssistantMessageID: row.AssistantMessageID, ToolCallID: row.ToolCallID, ToolName: row.ToolName,
		ContractDigest: row.ContractDigest, ArgsDigest: row.ArgsDigest, Owner: row.Owner,
		Lifecycle: row.Lifecycle, Reversibility: row.Reversibility, EvidencePolicy: row.EvidencePolicy,
		RecoveryPolicy: row.RecoveryPolicy, Status: row.Status, Invoked: row.Invoked,
		EvidenceKind: row.EvidenceKind, EvidenceRef: row.EvidenceRef, OwnerRef: row.OwnerRef,
		SourceRevision: row.SourceRevision, SourceRootDigest: row.SourceRootDigest, SourceVerdict: row.SourceVerdict,
		IsolationCode: row.IsolationCode, IsolationDisposition: row.IsolationDisposition,
		FailureCode: row.FailureCode, FailureClass: row.FailureClass, FailureRetryable: row.FailureRetryable,
		FailureOwnerRef: row.FailureOwnerRef, StartedAt: row.StartedAt, SettledAt: row.SettledAt,
	})
	if err != nil {
		return nil, nil, err
	}
	storedTarget, targetOK := parseValidTargetHandleFromAttribution(row.AttributionJson, row.ViewName)
	if isOutputView(row.ViewName) {
		if !targetOK || (strings.TrimSpace(key.TargetHandle) != "" && storedTarget != strings.TrimSpace(key.TargetHandle)) {
			return nil, rec, fmt.Errorf("%w: target binding mismatch for receipt %q", ErrOutcomeUnavailable, row.ID)
		}
	}
	tuple := OutcomeTuple{
		ReceiptID: row.ID, SessionID: row.SessionID, ProjectID: row.ProjectID,
		AssistantMessageID: row.AssistantMessageID.String, ToolCallID: row.ToolCallID,
		ToolName: row.ToolName, ViewName: row.ViewName, ArgsDigest: row.ArgsDigest,
		TargetHandle: storedTarget,
	}
	if err := auth(ctx, tuple); err != nil {
		// Preserve existing receipt on denial so callers never re-settle or lose receipt identity.
		return nil, rec, fmt.Errorf("%w: %w", ErrOutcomeUnauthorized, err)
	}
	if row.HeldState == "pending" {
		return nil, rec, ErrOutcomePending
	}
	loaded, err := s.hydrateRow(ctx, db.InvocationOutcomes{
		ReceiptID: row.ID, SessionID: row.SessionID, ProjectID: row.ProjectID,
		AssistantMessageID: row.AssistantMessageID.String, ToolCallID: row.ToolCallID,
		ToolName: row.ToolName, ViewName: row.ViewName, ArgsDigest: row.ArgsDigest,
		HeldHandle: row.HeldHandle, HeldState: row.HeldState, Outcome: row.OutcomeKind,
		BlobRelPath: row.BlobRelPath, BlobSha256: row.BlobSha256, RetainedBytes: row.RetainedBytes,
		FactsJson: row.FactsJson, AttributionJson: row.AttributionJson, ContinuationJson: row.ContinuationJson,
		ExportStatus: row.ExportStatus, ExportRelPath: row.ExportRelPath, ExportSha256: row.ExportSha256,
		ExportBytes: row.ExportBytes, ExportErrorCode: row.ExportErrorCode, ExportMetaJson: row.ExportMetaJson,
	})
	return loaded, rec, err
}

// AcquireOccurrenceInflight serializes concurrent duplicate requests for one
// exact occurrence BEFORE Begin through durable settlement.
func (s *OutcomeStore) AcquireOccurrenceInflight(ctx context.Context, key OccurrenceKey) (finish func(*LoadedOutcome, *api.InvocationReceipt, error), waited *LoadedOutcome, receipt *api.InvocationReceipt, err error) {
	if s == nil {
		return func(*LoadedOutcome, *api.InvocationReceipt, error) {}, nil, nil, nil
	}
	s.inflightMu.Lock()
	if active, ok := s.inflightOccs[key]; ok {
		s.inflightMu.Unlock()
		select {
		case <-active.done:
			return nil, active.res, active.receipt, active.err
		case <-ctx.Done():
			return nil, nil, nil, ctx.Err()
		}
	}
	entry := &inflightOutcome{done: make(chan struct{})}
	s.inflightOccs[key] = entry
	s.inflightMu.Unlock()

	var once sync.Once
	return func(res *LoadedOutcome, rec *api.InvocationReceipt, runErr error) {
		once.Do(func() {
			entry.res, entry.receipt, entry.err = res, rec, runErr
			s.inflightMu.Lock()
			delete(s.inflightOccs, key)
			s.inflightMu.Unlock()
			close(entry.done)
		})
	}, nil, nil, nil
}

// CompleteHeldOutcome persists the screened result of an asynchronously settled
// held invocation and transitions held_state from pending to settled.
func (s *OutcomeStore) CompleteHeldOutcome(
	ctx context.Context,
	rec OutcomeRecord,
	screenedBytes []byte,
) error {
	if s == nil || s.queries == nil {
		return fmt.Errorf("invocation outcome store is not configured")
	}
	if err := rec.Tuple.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(rec.HeldHandle) == "" {
		return fmt.Errorf("held handle is required")
	}
	if strings.TrimSpace(rec.AttributionJSON) == "" && isOutputView(rec.Tuple.ViewName) && strings.TrimSpace(rec.Tuple.TargetHandle) != "" {
		attrJSON, err := marshalTargetAttribution(rec.Tuple.ViewName, rec.Tuple.TargetHandle)
		if err != nil {
			return err
		}
		rec.AttributionJSON = attrJSON
	}
	rec.HeldState = "settled"
	releasePub := bloblifecycle.AcquirePublication(s.dataDir)
	blobRel, blobSHA, retained, storageErr := s.writePrivateBlobLocked(ctx, rec.Tuple.ProjectID, screenedBytes)
	if storageErr != nil {
		rec.Outcome = api.ToolResultOutcomeError
		rec.FactsJSON = `{"outcome":"error","codes":["` + OutcomeUnavailableCode + `"]}`
		blobRel, blobSHA, retained = "", "", 0
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	upsertErr := upsertOutcomeRow(ctx, s.queries, rec, blobRel, blobSHA, retained, nowStr)
	releasePub()
	if upsertErr != nil {
		return upsertErr
	}
	_ = s.PruneSessionOutcomes(ctx, rec.Tuple.SessionID)
	if storageErr != nil {
		return fmt.Errorf("%w: %w", ErrOutcomeUnavailable, storageErr)
	}
	return nil
}

// RecordExportResult updates CT07 export success/failure metadata alongside the
// original outcome matched by full trusted tuple.
func (s *OutcomeStore) RecordExportResult(ctx context.Context, tuple OutcomeTuple, exp OutcomeExport) error {
	if s == nil || s.queries == nil {
		return fmt.Errorf("invocation outcome store is not configured")
	}
	if err := tuple.Validate(); err != nil {
		return err
	}
	if exp.Status != "succeeded" && exp.Status != "failed" {
		return fmt.Errorf("invalid export status %q", exp.Status)
	}
	rows, err := s.queries.UpdateInvocationOutcomeExport(ctx, db.UpdateInvocationOutcomeExportParams{
		ExportStatus:       exp.Status,
		ExportRelPath:      exp.RelPath,
		ExportSha256:       exp.SHA256,
		ExportBytes:        exp.Bytes,
		ExportErrorCode:    exp.ErrorCode,
		ExportMetaJson:     exp.MetaJSON,
		UpdatedAt:          time.Now().UTC().Format(time.RFC3339Nano),
		ReceiptID:          tuple.ReceiptID,
		SessionID:          tuple.SessionID,
		ProjectID:          tuple.ProjectID,
		AssistantMessageID: tuple.AssistantMessageID,
		ToolCallID:         tuple.ToolCallID,
		ViewName:           tuple.ViewName,
		ArgsDigest:         tuple.ArgsDigest,
	})
	if err != nil {
		return fmt.Errorf("record export result: %w", err)
	}
	if rows != 1 {
		return ErrOutcomeNotFound
	}
	return nil
}

// LoadByTuple retrieves a private outcome by its full trusted tuple after
// verifying current authority. Never falls back to tool_call_id alone.
func (s *OutcomeStore) LoadByTuple(ctx context.Context, tuple OutcomeTuple, auth OutcomeAuthorizer) (*LoadedOutcome, error) {
	if s == nil || s.queries == nil {
		return nil, fmt.Errorf("invocation outcome store is not configured")
	}
	if err := tuple.Validate(); err != nil {
		return nil, err
	}
	if auth == nil {
		return nil, fmt.Errorf("%w: authorizer required", ErrOutcomeUnauthorized)
	}
	if err := auth(ctx, tuple); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOutcomeUnauthorized, err)
	}
	row, err := s.queries.GetInvocationOutcomeByTuple(ctx, db.GetInvocationOutcomeByTupleParams{
		ReceiptID:          tuple.ReceiptID,
		SessionID:          tuple.SessionID,
		ProjectID:          tuple.ProjectID,
		AssistantMessageID: tuple.AssistantMessageID,
		ToolCallID:         tuple.ToolCallID,
		ViewName:           tuple.ViewName,
		ArgsDigest:         tuple.ArgsDigest,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOutcomeNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load invocation outcome: %w", err)
	}
	return s.hydrateRow(ctx, row)
}

// LookupHeldTuple returns the stored trusted tuple bound to a held handle
// without reading blob bytes, independently verifying target attribution against
// the matched original assistant tool call and receipt args digest.
func (s *OutcomeStore) LookupHeldTuple(ctx context.Context, sessionID, projectID, heldHandle string) (OutcomeTuple, error) {
	if s == nil || s.queries == nil {
		return OutcomeTuple{}, ErrOutcomeNotFound
	}
	row, err := s.queries.GetInvocationOutcomeByHeldHandle(ctx, db.GetInvocationOutcomeByHeldHandleParams{
		SessionID:  strings.TrimSpace(sessionID),
		ProjectID:  strings.TrimSpace(projectID),
		HeldHandle: strings.TrimSpace(heldHandle),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return OutcomeTuple{}, ErrOutcomeNotFound
	}
	if err != nil {
		return OutcomeTuple{}, err
	}
	return verifiedHeldTuple(row)
}

// LoadByHeldHandle retrieves a held invocation outcome after independently
// verifying target attribution against the matched original assistant tool call
// and receipt args digest, then checking current authority.
func (s *OutcomeStore) LoadByHeldHandle(ctx context.Context, sessionID, projectID, heldHandle string, auth OutcomeAuthorizer) (*LoadedOutcome, error) {
	if s == nil || s.queries == nil {
		return nil, fmt.Errorf("invocation outcome store is not configured")
	}
	if auth == nil {
		return nil, fmt.Errorf("%w: authorizer required", ErrOutcomeUnauthorized)
	}
	row, err := s.queries.GetInvocationOutcomeByHeldHandle(ctx, db.GetInvocationOutcomeByHeldHandleParams{
		SessionID:  strings.TrimSpace(sessionID),
		ProjectID:  strings.TrimSpace(projectID),
		HeldHandle: strings.TrimSpace(heldHandle),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOutcomeNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load held invocation outcome: %w", err)
	}
	tuple, err := verifiedHeldTuple(row)
	if err != nil {
		return nil, err
	}
	if err := auth(ctx, tuple); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOutcomeUnauthorized, err)
	}
	if row.HeldState == "pending" {
		return nil, ErrOutcomePending
	}
	return s.hydrateRow(ctx, outcomeRowFromHeldRow(row))
}

func verifiedHeldTuple(row db.GetInvocationOutcomeByHeldHandleRow) (OutcomeTuple, error) {
	tuple := tupleFromOutcomeRow(outcomeRowFromHeldRow(row))
	if isOutputView(row.ViewName) {
		expectedTarget, origOK := verifyOriginalCallTarget(row.ToolName, row.ArgsDigest, row.ViewName, row.OriginalArgsJson)
		storedTarget, attrOK := parseValidTargetHandleFromAttribution(row.AttributionJson, row.ViewName)
		if !origOK || !attrOK || storedTarget != expectedTarget {
			return OutcomeTuple{}, fmt.Errorf("%w: held target binding mismatch for receipt %q", ErrOutcomeUnavailable, row.ReceiptID)
		}
		tuple.TargetHandle = expectedTarget
	}
	return tuple, nil
}

func outcomeRowFromHeldRow(row db.GetInvocationOutcomeByHeldHandleRow) db.InvocationOutcomes {
	return db.InvocationOutcomes{
		ReceiptID: row.ReceiptID, SessionID: row.SessionID, ProjectID: row.ProjectID,
		AssistantMessageID: row.AssistantMessageID, ToolCallID: row.ToolCallID, ToolName: row.ToolName,
		ViewName: row.ViewName, ArgsDigest: row.ArgsDigest, HeldHandle: row.HeldHandle,
		HeldState: row.HeldState, Outcome: row.Outcome, BlobRelPath: row.BlobRelPath,
		BlobSha256: row.BlobSha256, RetainedBytes: row.RetainedBytes, FactsJson: row.FactsJson,
		AttributionJson: row.AttributionJson, ContinuationJson: row.ContinuationJson,
		ExportStatus: row.ExportStatus, ExportRelPath: row.ExportRelPath, ExportSha256: row.ExportSha256,
		ExportBytes: row.ExportBytes, ExportErrorCode: row.ExportErrorCode, ExportMetaJson: row.ExportMetaJson,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

// RunOnce serializes concurrent duplicate attempts for the exact same trusted
// tuple so a consuming reader executes at most once. If a durable outcome
// already exists for the tuple, it replays it after verifying current authority.
func (s *OutcomeStore) RunOnce(
	ctx context.Context,
	tuple OutcomeTuple,
	auth OutcomeAuthorizer,
	execute func(context.Context) (*LoadedOutcome, error),
) (*LoadedOutcome, error) {
	if s == nil || s.queries == nil {
		return nil, fmt.Errorf("invocation outcome store is not configured")
	}
	if err := tuple.Validate(); err != nil {
		return nil, err
	}
	if auth == nil {
		return nil, fmt.Errorf("%w: authorizer required", ErrOutcomeUnauthorized)
	}
	if err := auth(ctx, tuple); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOutcomeUnauthorized, err)
	}
	if existing, err := s.LoadByTuple(ctx, tuple, auth); err == nil || errors.Is(err, ErrOutcomeUnavailable) {
		return existing, err
	} else if !errors.Is(err, ErrOutcomeNotFound) {
		return nil, err
	}

	s.inflightMu.Lock()
	if active, ok := s.inflight[tuple]; ok {
		s.inflightMu.Unlock()
		select {
		case <-active.done:
			return active.res, active.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	entry := &inflightOutcome{done: make(chan struct{})}
	s.inflight[tuple] = entry
	s.inflightMu.Unlock()

	defer func() {
		s.inflightMu.Lock()
		delete(s.inflight, tuple)
		s.inflightMu.Unlock()
		close(entry.done)
	}()

	// Re-check durable store after winning the in-flight slot.
	if existing, err := s.LoadByTuple(ctx, tuple, auth); err == nil || errors.Is(err, ErrOutcomeUnavailable) {
		entry.res, entry.err = existing, err
		return existing, err
	} else if !errors.Is(err, ErrOutcomeNotFound) {
		entry.err = err
		return nil, err
	}

	res, err := execute(ctx)
	entry.res, entry.err = res, err
	return res, err
}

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
