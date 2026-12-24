// Package invocation records calls across subsystem-owner boundaries.
package invocation

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/pagecursor"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// Start is the immutable input to a receipt.
type Start struct {
	ProjectID          string
	SessionID          string
	AssistantMessageID string
	ToolCallID         string
	ToolName           string
	Args               map[string]any
	Contract           toolcontract.Contract
}

// Settlement is the terminal receipt projection for the selected operation.
type Settlement struct {
	Status           api.InvocationStatus
	Invoked          bool
	EvidenceKind     string
	EvidenceRef      string
	OwnerRef         string
	SourceRevision   string
	SourceRootDigest string
	// SourceVerdict is a command or verify subsystem owner's terminal reading.
	SourceVerdict string
	Failure       *api.InvocationFailure
	Isolation     *api.InvocationIsolation
}

// UnansweredReceipt is a settled invocation missing its transcript result.
type UnansweredReceipt struct {
	SessionID          string
	AssistantMessageID string
	Receipt            api.InvocationReceipt
}

// Recorder persists invocation receipts.
type Recorder interface {
	Begin(context.Context, Start) (*api.InvocationReceipt, error)
	Settle(context.Context, string, Settlement) (*api.InvocationReceipt, error)
	// Record writes a settlement that Settled worked out, in the caller's transaction.
	Record(context.Context, *sql.Tx, api.InvocationReceipt) error
	ListSession(context.Context, string) ([]api.InvocationReceipt, error)
	ListSessionPage(ctx context.Context, sessionID string, cursor string, limit int) (api.InvocationReceiptList, error)
	InterruptRunning(context.Context) (int64, error)
}

// ProjectionRecoveryRecorder finds settled receipts whose transcript
// projection is missing without enumerating sessions or transcript history.
type ProjectionRecoveryRecorder interface {
	Recorder
	ListSettledWithoutResult(context.Context) ([]UnansweredReceipt, error)
}

// SessionInterrupter closes in-flight receipts for one stopped session.
type SessionInterrupter interface {
	InterruptRunningSession(context.Context, string) (int64, error)
}

// SessionProjectionRecoveryRecorder closes and repairs one session without
// scanning its transcript or unrelated sessions.
type SessionProjectionRecoveryRecorder interface {
	SessionInterrupter
	ListSettledWithoutResultForSession(context.Context, string) ([]UnansweredReceipt, error)
}

// SQLRecorder stores receipts in the main database.
type SQLRecorder struct {
	database db.Handle
	queries  *db.Queries
	// roots lists a session's project roots for displaying recorded paths.
	roots func(ctx context.Context, sessionID string) ([]projectroot.RootRef, string)
}

// SetRoots names how a session's recorded host paths are displayed.
func (r *SQLRecorder) SetRoots(roots func(ctx context.Context, sessionID string) ([]projectroot.RootRef, string)) {
	r.roots = roots
}

// pathDisplay renders recorded absolute paths as the session's workspace paths.
func (r *SQLRecorder) pathDisplay(ctx context.Context, sessionID string) func(string) string {
	if r == nil || r.roots == nil {
		return nil
	}
	roots, active := r.roots(ctx, sessionID)
	if len(roots) == 0 {
		return nil
	}
	return func(path string) string { return projectroot.DisplayAbsolute(roots, active, path) }
}

// NewSQLRecorder builds a durable recorder.
func NewSQLRecorder(database db.Handle) *SQLRecorder {
	if database == nil {
		return &SQLRecorder{}
	}
	return &SQLRecorder{database: database, queries: db.New(database)}
}

// Settled works out the terminal receipt of a begun call without writing it, so
// a result can show the receipt that Record later stores with it. A settlement
// the ledger cannot accept is a host fault: the receipt is that fault's and the
// returned SettlementRefusedError carries it.
func Settled(begun api.InvocationReceipt, in Settlement) (api.InvocationReceipt, error) {
	if violation := validateSettlement(in); violation != nil {
		receipt := settledReceipt(begun, hostFaultSettlement(in.Invoked))
		return receipt, &SettlementRefusedError{ReceiptID: begun.ID, Receipt: &receipt, Violation: violation}
	}
	return settledReceipt(begun, in), nil
}

func settledReceipt(begun api.InvocationReceipt, in Settlement) api.InvocationReceipt {
	// The ledger stores times as text, which keeps no monotonic reading.
	settled := time.Now().UTC().Round(0)
	receipt := begun
	receipt.Status, receipt.Invoked = in.Status, in.Invoked
	receipt.Evidence = api.InvocationEvidence{Kind: strings.TrimSpace(in.EvidenceKind), Ref: in.EvidenceRef, OwnerRef: in.OwnerRef}
	receipt.Failure = storedFailure(in.Failure)
	receipt.Isolation = storedIsolation(in.Isolation)
	receipt.SourceRevision, receipt.SourceRootDigest, receipt.SourceVerdict = in.SourceRevision, in.SourceRootDigest, in.SourceVerdict
	receipt.SettledAt = &settled
	return receipt
}

// Settle records one terminal outcome exactly once. A settlement the ledger
// cannot accept is a host fault: the receipt settles as one and the returned
// SettlementRefusedError carries it.
func (r *SQLRecorder) Settle(ctx context.Context, id string, in Settlement) (*api.InvocationReceipt, error) {
	if r == nil || r.database == nil || r.queries == nil {
		return nil, fmt.Errorf("invocation recorder is not configured")
	}
	var receipt api.InvocationReceipt
	var refused *SettlementRefusedError
	err := db.InTx(ctx, r.database, r.queries, nil, func(q *db.Queries, tx *sql.Tx) error {
		row, err := q.GetInvocationReceipt(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return notRunning(id)
		}
		if err != nil {
			return fmt.Errorf("load invocation receipt: %w", err)
		}
		begun, err := receiptFromRow(row)
		if err != nil {
			return err
		}
		if receipt, err = Settled(*begun, in); err != nil && !errors.As(err, &refused) {
			return err
		}
		return r.Record(ctx, tx, receipt)
	})
	if refused != nil {
		if err != nil {
			refused.Receipt, refused.Violation = nil, errors.Join(refused.Violation, fmt.Errorf("record host fault: %w", err))
		}
		return nil, refused
	}
	if err != nil {
		return nil, err
	}
	return &receipt, nil
}

// errReceiptNotRunning marks a second settlement of one receipt.
var errReceiptNotRunning = errors.New("invocation receipt is not running")

func notRunning(id string) error {
	return &SettlementRefusedError{ReceiptID: id, Violation: fmt.Errorf("%w: %q", errReceiptNotRunning, id)}
}

func validateSettlement(in Settlement) error {
	if !terminalStatus(in.Status) {
		return fmt.Errorf("terminal invocation status required")
	}
	if strings.TrimSpace(in.EvidenceKind) == "" {
		return fmt.Errorf("invocation evidence kind is required")
	}
	if in.Status == api.InvocationStatusCompleted && in.Failure != nil {
		return fmt.Errorf("completed invocation cannot carry failure")
	}
	if in.Status != api.InvocationStatusCompleted && failureCode(in.Failure) == "" {
		return fmt.Errorf("non-completed invocation failure code is required")
	}
	if err := validateIsolationSettlement(in); err != nil {
		return err
	}
	if !sourceVerdict(in.SourceVerdict) {
		return fmt.Errorf("invocation source verdict %q is not a terminal reading", in.SourceVerdict)
	}
	return nil
}

// Record writes a worked-out settlement in the caller's transaction. A receipt
// that is no longer running is refused.
func (r *SQLRecorder) Record(ctx context.Context, tx *sql.Tx, receipt api.InvocationReceipt) error {
	if r == nil || r.queries == nil || tx == nil {
		return fmt.Errorf("invocation recorder is not configured")
	}
	if receipt.SettledAt == nil {
		return fmt.Errorf("invocation receipt %q has no settlement", receipt.ID)
	}
	invoked := int64(0)
	if receipt.Invoked {
		invoked = 1
	}
	rows, err := r.queries.WithTx(tx).SettleInvocationReceipt(ctx, db.SettleInvocationReceiptParams{
		Status: string(receipt.Status), Invoked: invoked, EvidenceKind: receipt.Evidence.Kind,
		EvidenceRef: receipt.Evidence.Ref, OwnerRef: receipt.Evidence.OwnerRef,
		FailureCode: failureCode(receipt.Failure), FailureClass: failureClass(receipt.Failure),
		FailureRetryable: failureRetryable(receipt.Failure), FailureOwnerRef: failureOwnerRef(receipt.Failure),
		IsolationCode: isolationCode(receipt.Isolation), IsolationDisposition: isolationDisposition(receipt.Isolation),
		SourceRevision: receipt.SourceRevision, SourceRootDigest: receipt.SourceRootDigest,
		SourceVerdict: receipt.SourceVerdict,
		SettledAt:     nullableString(receipt.SettledAt.Format(time.RFC3339Nano)), ID: receipt.ID,
	})
	if err != nil {
		return fmt.Errorf("settle invocation receipt: %w", err)
	}
	if rows != 1 {
		return notRunning(receipt.ID)
	}
	return nil
}

// ListSession returns receipts in invocation order.
func (r *SQLRecorder) ListSession(ctx context.Context, sessionID string) ([]api.InvocationReceipt, error) {
	if r == nil || r.queries == nil {
		return nil, fmt.Errorf("invocation recorder is not configured")
	}
	rows, err := r.queries.ListSessionInvocationReceipts(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]api.InvocationReceipt, 0, len(rows))
	for _, row := range rows {
		receipt, convertErr := receiptFromRow(row)
		if convertErr != nil {
			return nil, convertErr
		}
		out = append(out, *receipt)
	}
	return out, nil
}

// InvocationPosition is the sealed keyset position for session invocations.
type InvocationPosition struct {
	StartedAt string `json:"started_at"`
	ID        string `json:"id"`
}

// InvocationPages encodes and decodes session invocation cursors.
var InvocationPages = pagecursor.For[InvocationPosition]("session_invocations")

// ListSessionPage returns one page of receipts in invocation order.
func (r *SQLRecorder) ListSessionPage(ctx context.Context, sessionID string, cursor string, limit int) (api.InvocationReceiptList, error) {
	var rows []db.InvocationReceipts
	var err error
	if cursor == "" {
		rows, err = r.queries.ListSessionInvocationReceiptsFirstPage(ctx, db.ListSessionInvocationReceiptsFirstPageParams{
			SessionID:  sessionID,
			LimitCount: int64(limit + 1),
		})
	} else {
		pos, decodeErr := InvocationPages.Decode(cursor, pagecursor.Scope(sessionID))
		if decodeErr != nil {
			return api.InvocationReceiptList{}, decodeErr
		}
		rows, err = r.queries.ListSessionInvocationReceiptsAfterKeyset(ctx, db.ListSessionInvocationReceiptsAfterKeysetParams{
			SessionID:  sessionID,
			StartedAt:  pos.StartedAt,
			ID:         pos.ID,
			LimitCount: int64(limit + 1),
		})
	}
	if err != nil {
		return api.InvocationReceiptList{}, err
	}

	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	out := make([]api.InvocationReceipt, 0, len(rows))
	for _, row := range rows {
		receipt, convertErr := receiptFromRow(row)
		if convertErr != nil {
			return api.InvocationReceiptList{}, convertErr
		}
		out = append(out, *receipt)
	}

	var nextCursor string
	if hasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		c, err := InvocationPages.Encode(pagecursor.Scope(sessionID), InvocationPosition{
			StartedAt: last.StartedAt,
			ID:        last.ID,
		})
		if err != nil {
			return api.InvocationReceiptList{}, err
		}
		nextCursor = c
	}
	return api.InvocationReceiptList{
		Invocations: out,
		NextCursor:  nextCursor,
	}, nil
}

// ListSettledWithoutResult returns one bounded repair page across sessions.
func (r *SQLRecorder) ListSettledWithoutResult(ctx context.Context) ([]UnansweredReceipt, error) {
	if r == nil || r.queries == nil {
		return nil, fmt.Errorf("invocation recorder is not configured")
	}
	rows, err := r.queries.ListSettledInvocationReceiptsWithoutResult(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]UnansweredReceipt, 0, len(rows))
	for _, row := range rows {
		receipt, convertErr := receiptFromRow(row)
		if convertErr != nil {
			return nil, convertErr
		}
		out = append(out, UnansweredReceipt{SessionID: row.SessionID, AssistantMessageID: row.AssistantMessageID.String, Receipt: *receipt})
	}
	return out, nil
}

// ListSettledWithoutResultForSession returns one bounded repair page for one session.
func (r *SQLRecorder) ListSettledWithoutResultForSession(ctx context.Context, sessionID string) ([]UnansweredReceipt, error) {
	if r == nil || r.queries == nil {
		return nil, fmt.Errorf("invocation recorder is not configured")
	}
	rows, err := r.queries.ListSessionSettledInvocationReceiptsWithoutResult(ctx, strings.TrimSpace(sessionID))
	if err != nil {
		return nil, err
	}
	out := make([]UnansweredReceipt, 0, len(rows))
	for _, row := range rows {
		receipt, convertErr := receiptFromRow(db.InvocationReceipts(row))
		if convertErr != nil {
			return nil, convertErr
		}
		out = append(out, UnansweredReceipt{SessionID: row.SessionID, AssistantMessageID: row.AssistantMessageID.String, Receipt: *receipt})
	}
	return out, nil
}

// InterruptRunning closes receipts whose caller did not survive restart.
func (r *SQLRecorder) InterruptRunning(ctx context.Context) (int64, error) {
	if r == nil || r.queries == nil {
		return 0, fmt.Errorf("invocation recorder is not configured")
	}
	return r.interruptModelAndPrograms(ctx, "")
}

func (r *SQLRecorder) InterruptRunningSession(ctx context.Context, sessionID string) (int64, error) {
	if r == nil || r.queries == nil {
		return 0, fmt.Errorf("invocation recorder is not configured")
	}
	if strings.TrimSpace(sessionID) == "" {
		return 0, fmt.Errorf("session identity required")
	}
	return r.interruptModelAndPrograms(ctx, strings.TrimSpace(sessionID))
}

// ArgsDigest identifies the exact structured argument object.
func ArgsDigest(args map[string]any) (string, error) {
	digest, err := jsonvalue.CanonicalDigest(args)
	if err != nil {
		return "", fmt.Errorf("canonical invocation args: %w", err)
	}
	return digest, nil
}

// ToolArgsDigest identifies the execution-relevant arguments for one tool call,
// omitting display-only metadata declared on the tool contract.
func ToolArgsDigest(tool string, args map[string]any) (string, error) {
	if args != nil {
		if contract, ok := toolcontract.Lookup(strings.TrimSpace(strings.ToLower(tool))); ok && len(contract.DisplayOnlyArgs) > 0 {
			omit := false
			for _, key := range contract.DisplayOnlyArgs {
				if _, exists := args[key]; exists {
					omit = true
					break
				}
			}
			if omit {
				filtered := make(map[string]any, len(args))
				for k, v := range args {
					if !slices.Contains(contract.DisplayOnlyArgs, k) {
						filtered[k] = v
					}
				}
				return ArgsDigest(filtered)
			}
		}
	}
	return ArgsDigest(args)
}

func terminalStatus(status api.InvocationStatus) bool {
	return status.IsTerminal()
}

func receiptFromRow(row db.InvocationReceipts) (*api.InvocationReceipt, error) {
	started, err := time.Parse(time.RFC3339Nano, row.StartedAt)
	if err != nil {
		return nil, fmt.Errorf("parse invocation started_at: %w", err)
	}
	var settled *time.Time
	if row.SettledAt.Valid {
		value, parseErr := time.Parse(time.RFC3339Nano, row.SettledAt.String)
		if parseErr != nil {
			return nil, fmt.Errorf("parse invocation settled_at: %w", parseErr)
		}
		settled = &value
	}
	evidenceKind := strings.TrimSpace(row.EvidenceKind)
	if evidenceKind == "" {
		evidenceKind = "pending"
	}
	failure := invocationFailureFromRow(row)
	boundary := invocationIsolationFromRow(row)
	status := api.InvocationStatus(row.Status)
	invoked := row.Invoked == 1
	if err := validateIsolationSettlement(Settlement{
		Status: status, Invoked: invoked, Failure: failure, Isolation: boundary,
	}); err != nil {
		return nil, fmt.Errorf("read invocation receipt isolation: %w", err)
	}
	return &api.InvocationReceipt{
		ID: row.ID, Tool: row.ToolName, ToolCallID: row.ToolCallID,
		ContractDigest: row.ContractDigest, ArgsDigest: row.ArgsDigest,
		Owner: row.Owner, Lifecycle: row.Lifecycle, Reversibility: row.Reversibility,
		EvidencePolicy: row.EvidencePolicy, RecoveryPolicy: row.RecoveryPolicy,
		Status: status, Invoked: invoked,
		Evidence:       api.InvocationEvidence{Kind: evidenceKind, Ref: row.EvidenceRef, OwnerRef: row.OwnerRef},
		Failure:        failure,
		Isolation:      boundary,
		SourceRevision: row.SourceRevision, SourceRootDigest: row.SourceRootDigest,
		SourceVerdict: row.SourceVerdict,
		StartedAt:     started, SettledAt: settled,
	}, nil
}

func sourceVerdict(verdict string) bool {
	switch verdict {
	case "", api.SourceVerdictPassed, api.SourceVerdictFailed, api.SourceVerdictUnverifiable:
		return true
	default:
		return false
	}
}

// SourceRevisionForRoot binds a root to its process-local worktree generation.
func SourceRevisionForRoot(root string) (revision, rootDigest string) {
	root = strings.TrimSpace(root)
	if root == "" {
		return "", ""
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", ""
	}
	abs = filepath.Clean(abs)
	epoch := repochange.CurrentEpoch(abs)
	if strings.TrimSpace(epoch.BootID) == "" || epoch.Value == 0 {
		return "", ""
	}
	sum := sha256.Sum256([]byte(abs))
	return epoch.BootID + ":" + strconv.FormatUint(epoch.Value, 10), hex.EncodeToString(sum[:])
}

func failureCode(failure *api.InvocationFailure) string {
	if failure == nil {
		return ""
	}
	return strings.TrimSpace(failure.Code)
}

func failureClass(failure *api.InvocationFailure) string {
	if failure == nil {
		return ""
	}
	return strings.TrimSpace(failure.Class)
}

func failureRetryable(failure *api.InvocationFailure) int64 {
	if failure != nil && failure.Retryable {
		return 1
	}
	return 0
}

func failureOwnerRef(failure *api.InvocationFailure) string {
	if failure == nil {
		return ""
	}
	return strings.TrimSpace(failure.OwnerRef)
}

func isolationCode(boundary *api.InvocationIsolation) string {
	if boundary == nil {
		return ""
	}
	return strings.TrimSpace(boundary.Code)
}

func isolationDisposition(boundary *api.InvocationIsolation) string {
	if boundary == nil {
		return ""
	}
	return strings.TrimSpace(boundary.Disposition)
}

func invocationFailureFromRow(row db.InvocationReceipts) *api.InvocationFailure {
	if strings.TrimSpace(row.FailureCode) == "" {
		return nil
	}
	return &api.InvocationFailure{
		Code: row.FailureCode, Class: row.FailureClass,
		Retryable: row.FailureRetryable == 1, OwnerRef: row.FailureOwnerRef,
	}
}

func invocationIsolationFromRow(row db.InvocationReceipts) *api.InvocationIsolation {
	if strings.TrimSpace(row.IsolationCode) == "" {
		return nil
	}
	return &api.InvocationIsolation{
		Code: row.IsolationCode, Disposition: row.IsolationDisposition,
	}
}

// storedFailure is failure as the ledger keeps it: its columns, not its details.
func storedFailure(failure *api.InvocationFailure) *api.InvocationFailure {
	if failureCode(failure) == "" {
		return nil
	}
	return &api.InvocationFailure{
		Code: failureCode(failure), Class: failureClass(failure),
		Retryable: failure.Retryable, OwnerRef: failureOwnerRef(failure),
	}
}

func storedIsolation(boundary *api.InvocationIsolation) *api.InvocationIsolation {
	if isolationCode(boundary) == "" {
		return nil
	}
	return &api.InvocationIsolation{Code: isolationCode(boundary), Disposition: isolationDisposition(boundary)}
}

func nullableString(value string) sql.NullString {
	value = strings.TrimSpace(value)
	return sql.NullString{String: value, Valid: value != ""}
}
