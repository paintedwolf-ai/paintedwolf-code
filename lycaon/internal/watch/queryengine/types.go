// Package queryengine implements the shared SQL query subscription engine
// for host plans, agent wait/subscribe builtins, and standing watches.
package queryengine

import (
	"context"
	"database/sql"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

const (
	MaxEvaluationRows     = 10_000
	OccurrencePageSize    = 1_000
	MaxInlineBytes        = 2_048
	MaxBatchBytes         = 4_096
	PerProjectPinQuota    = 50_000
	MaxConcurrentAgentPer = 2
	MaxConsecutiveSQLFail = 3
	DefaultHandleLifetime = 7 * 24 * time.Hour
)

// retryDelays is the backoff of an evaluation that did not commit. A read that
// is still contended after the last one ends the watch.
var retryDelays = [...]time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second}

// StoreKey uniquely identifies one entry in a subscription's position vector.
type StoreKey struct {
	Database string `json:"database,omitempty"`
	// Root is the project root whose part of an observed store is read; empty
	// stands for the whole project.
	Root  string `json:"root,omitempty"`
	Store string `json:"store"`
	Table string `json:"table,omitempty"`
}

// PositionVector holds the revision of every store/table in a read set.
type PositionVector struct {
	Entries map[StoreKey]int64 `json:"entries"`
}

// NewPositionVector returns an initialized PositionVector.
func NewPositionVector() PositionVector {
	return PositionVector{Entries: map[StoreKey]int64{}}
}

// Clone returns a deep copy of the position vector.
func (v PositionVector) Clone() PositionVector {
	out := NewPositionVector()
	for k, rev := range v.Entries {
		out.Entries[k] = rev
	}
	return out
}

// AtLeast reports whether every entry in v is >= the corresponding entry in other.
func (v PositionVector) AtLeast(other PositionVector) bool {
	for k, oRev := range other.Entries {
		if v.Entries[k] < oRev {
			return false
		}
	}
	return true
}

// AnyAdvanced reports whether any entry in v is strictly > other.
func (v PositionVector) AnyAdvanced(other PositionVector) bool {
	for k, rev := range v.Entries {
		if rev > other.Entries[k] {
			return true
		}
	}
	return false
}

// AdvanceKind is the closed set of subscription advance kinds.
type AdvanceKind string

const (
	AdvanceData AdvanceKind = "data"
	// AdvanceObserved is an advance of an in-memory store. It is never stored.
	AdvanceObserved   AdvanceKind = "observed"
	AdvanceVisibility AdvanceKind = "visibility"
	AdvanceCatalog    AdvanceKind = "catalog"
)

// VisibilityReason is the typed reason carried by a basis_changed delivery.
type VisibilityReason string

const (
	VisRootAttached     VisibilityReason = "root_attached"
	VisRootDetached     VisibilityReason = "root_detached"
	VisRootReplaced     VisibilityReason = "root_replaced"
	VisRootHidden       VisibilityReason = "root_hidden"
	VisReadGrantChanged VisibilityReason = "read_grant_changed"
	VisRedactionChanged VisibilityReason = "redaction_changed"
)

// ScheduleClass separates host plans from agent-authored subscriptions.
type ScheduleClass string

const (
	ClassHost  ScheduleClass = "host"
	ClassAgent ScheduleClass = "agent"
)

// PresentationClass distinguishes primary presentation (host plans only) from
// reference matches (all agent subscriptions).
type PresentationClass string

const (
	PresentationPrimary   PresentationClass = "primary"
	PresentationReference PresentationClass = "reference"
)

// SubscriptionState is the lifecycle state of a query subscription.
type SubscriptionState string

const (
	StateReconciling            SubscriptionState = "reconciling"
	StateWaitingForCompleteness SubscriptionState = "waiting_for_completeness"
	StateArmed                  SubscriptionState = "armed"
	StatePaused                 SubscriptionState = "paused"
	StateTerminal               SubscriptionState = "terminal"
)

// TerminalReason is the closed set of WATCH_TERMINAL reasons.
type TerminalReason string

const (
	TerminalCompleted        TerminalReason = "completed"
	TerminalExpired          TerminalReason = "expired"
	TerminalCanceled         TerminalReason = "canceled"
	TerminalAuthorityLost    TerminalReason = "authority_lost"
	TerminalUnsettledInputs  TerminalReason = "unsettled_inputs"
	TerminalFeedsOwnDelivery TerminalReason = "feeds_own_delivery"
	TerminalRelationRemoved  TerminalReason = "relation_removed"
	// A saved view the statement reads was given another definition.
	TerminalDefinitionChanged TerminalReason = "definition_changed"
	TerminalBudget            TerminalReason = "budget"
	TerminalSQLError          TerminalReason = "sql_error"
)

// DeliveryReason is the typed reason on a DeliveryEnvelope.
type DeliveryReason string

const (
	DeliveryChanged      DeliveryReason = "changed"
	DeliverySatisfied    DeliveryReason = "satisfied"
	DeliveryOccurrences  DeliveryReason = "occurrences"
	DeliveryEpochReset   DeliveryReason = "epoch_reset"
	DeliveryOverflow     DeliveryReason = "overflow"
	DeliveryBasisChanged DeliveryReason = "basis_changed"
	DeliveryEndOfOutput  DeliveryReason = "end_of_output"
	DeliveryTerminal     DeliveryReason = "terminal"
)

// EvalErrorCode distinguishes budget vs runtime SQL errors.
type EvalErrorCode string

const (
	EvalErrBudget   EvalErrorCode = "budget"
	EvalErrSQLError EvalErrorCode = "sql_error"
	// The statement's saved tables or views are not the ones it was admitted with.
	EvalErrRelationRemoved   EvalErrorCode = "relation_removed"
	EvalErrDefinitionChanged EvalErrorCode = "definition_changed"
)

// EvalError is returned by SourceEvaluator.Evaluate on budget or SQL failure.
type EvalError struct {
	Code    EvalErrorCode
	Limit   string // which budget limit was exceeded (instructions, deadline, heap, temp, rows, lifetime)
	Message string
}

func (e *EvalError) Error() string {
	if e.Limit != "" {
		return "WATCH_QUERY_EVALUATION_FAILED (" + string(e.Code) + ": " + e.Limit + "): " + e.Message
	}
	return "WATCH_QUERY_EVALUATION_FAILED (" + string(e.Code) + "): " + e.Message
}

// Row is one typed result row produced by an evaluation.
type Row struct {
	Values          []sqlshape.ParamValue `json:"values"`
	Untrusted       bool                  `json:"untrusted,omitempty"`
	Persistable     bool                  `json:"persistable,omitempty"`
	OccurrenceEpoch string                `json:"occurrence_epoch,omitempty"`
	OccurrenceSeq   int64                 `json:"occurrence_seq,omitempty"`
	DueInstant      *time.Time            `json:"due_instant,omitempty"`
	StoredWall      *time.Time            `json:"stored_wall,omitempty"`
	StoredMono      *time.Duration        `json:"stored_mono,omitempty"`
	Enrichment      map[string]any        `json:"enrichment,omitempty"`
}

// BranchResult holds one branch's rows and completeness for UNION/UNION ALL in satisfied mode.
type BranchResult struct {
	Complete bool
	Rows     []Row
}

// EvalSnapshot is the result of evaluating a subscription at one read basis.
type EvalSnapshot struct {
	Columns               []string
	Rows                  []Row
	Branches              []BranchResult // non-empty for compound queries in satisfied mode
	Complete              bool
	IncompleteReason      string
	Position              PositionVector
	VisibilityFingerprint string
	AttachmentIDs         map[string]string
	WallClock             time.Time
	MonoClock             time.Duration
	// Occurrence metadata at this snapshot.
	OccurrenceEpoch     string
	OldestRetainedSeq   int64
	LatestOccurrenceSeq int64
	HasMorePages        bool
	EndOfOutput         bool
	// Produced clock rows (including rows filtered out by other WHERE predicates)
	// so due-time calculation covers every produced row (SD21 §8).
	ClockRows []Row
	// NextGeneratedDue is the next due instant for a generated relation (calendar).
	NextGeneratedDue *time.Time
}

// OccurrenceWatermark captures an occurrence relation's state at registration.
type OccurrenceWatermark struct {
	Epoch             string
	LatestSeq         int64
	OldestRetainedSeq int64
	OpenKeys          []int64 // for --since open
}

// RouteContext identifies the recipient's authority and visibility scope.
type RouteContext struct {
	ProjectID             string
	SessionID             string
	OwnerID               string
	Role                  string
	VisibilityFingerprint string
	WorkspaceID           string
	BaselineID            string
	IncludedResults       []string
	CatalogVersion        int64
}

// SourceEvaluator is the Go interface bridging the subscription engine to
// SQLite execution and relation readers (SD22 question/time relations, SD11
// scan relations, SD24 root relations, etc.).
type SourceEvaluator interface {
	Authorize(ctx context.Context, route RouteContext, req sqlshape.AnalyzeRequest) (sqlshape.AuthorizerFacts, error)
	// OpenWatermark opens the sources a registration watermark reads. It runs
	// before the registration transaction, which holds the host's only writer.
	OpenWatermark(ctx context.Context, route RouteContext, req sqlshape.AnalyzeRequest, analysis *sqlshape.Analysis) (WatermarkSource, error)
	Evaluate(ctx context.Context, route RouteContext, sub *Subscription) (EvalSnapshot, error)
	ValidateBasis(ctx context.Context, route RouteContext, snap EvalSnapshot) (bool, error)
	// CheckKnownKeys optionally checks whether bound unique key values exist in
	// the preview snapshot (SD21 §5b).
	CheckKnownKeys(ctx context.Context, route RouteContext, req sqlshape.AnalyzeRequest, analysis *sqlshape.Analysis) (map[string]bool, error)
}

// WatermarkSource reads one registration watermark. Read runs inside the
// registration transaction tx, or with a nil tx when the engine has no store,
// so host revisions and the retention pin come from one transaction.
type WatermarkSource interface {
	Read(ctx context.Context, tx *sql.Tx) (PositionVector, OccurrenceWatermark, error)
	Close() error
}

// HostKeyProvider supplies the host watch root key from the credential store.
// It is never persisted beside row hashes.
type HostKeyProvider interface {
	HostWatchKey() ([]byte, error)
}

// ChangeDescription reports exact multiset or keyed transition counts.
type ChangeDescription struct {
	Added          int                     `json:"added"`
	Removed        int                     `json:"removed"`
	Updated        int                     `json:"updated,omitempty"`
	BecameEmpty    bool                    `json:"became_empty,omitempty"`
	BecameNonEmpty bool                    `json:"became_non_empty,omitempty"`
	KeyStability   sqlshape.KeyStability   `json:"key_stability,omitempty"`
	RemovedKeys    [][]sqlshape.ParamValue `json:"removed_keys,omitempty"` // populated only for KeyDisclosureRetained
}

// OverflowNotice reports unexamined source rows evicted before evaluation.
type OverflowNotice struct {
	Epoch        string `json:"epoch"`
	GapFirstSeq  int64  `json:"gap_first_seq"`
	GapLastSeq   int64  `json:"gap_last_seq"`
	EligibleLost string `json:"eligible_lost"` // always "unknown"; never reconstructed
}

// MissedInstants summarizes coalesced due instants across downtime (SD21 §8).
type MissedInstants struct {
	Count int       `json:"count"`
	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
}

// OccurrenceKeyRef carries durable occurrence key metadata when non-persistable
// row content cannot be persisted across a restart, without fabricating empty
// row shells in DeliveryEnvelope.Rows (SD21 §13).
type OccurrenceKeyRef struct {
	Epoch string `json:"epoch,omitempty"`
	Seq   int64  `json:"seq"`
}

// RetainedBodyStore persists screened persistable row payloads through the
// host retained-result store with explicit lifetime (SD21 §13).
type RetainedBodyStore interface {
	StoreRetainedRows(ctx context.Context, watchID, refID string, rows []Row, expiresAt time.Time) (handle string, err error)
	LoadRetainedRows(ctx context.Context, handle string) ([]Row, error)
	DeleteRetainedRows(ctx context.Context, handle string) error
}

// PresentationArbiter owns recipient-visible presentation under a stable
// reservation ID so acknowledgement loss after presentation never produces a
// duplicate recipient-visible effect (SD22 §5).
type PresentationArbiter interface {
	Present(ctx context.Context, reservationID string, env DeliveryEnvelope) error
}

// DeliveryEnvelope is the structured output of a subscription fire or notice (SD21 §13).
type DeliveryEnvelope struct {
	Handle                string             `json:"handle"`
	WatchID               string             `json:"watch_id"`
	StatementHash         string             `json:"statement_hash"`
	Mode                  sqlshape.Mode      `json:"mode"`
	Reason                DeliveryReason     `json:"reason"`
	VisibilityReason      VisibilityReason   `json:"visibility_reason,omitempty"`
	TerminalReason        TerminalReason     `json:"terminal_reason,omitempty"`
	PositionToken         string             `json:"position_token"`
	Complete              bool               `json:"complete"`
	TotalCount            int                `json:"total_count"`
	DeliveredCount        int                `json:"delivered_count"`
	OmittedCount          int                `json:"omitted_count"`
	CompactedCount        int                `json:"compacted_count,omitempty"`
	EvidenceExpired       bool               `json:"evidence_expired,omitempty"`
	Change                *ChangeDescription `json:"change,omitempty"`
	Overflow              *OverflowNotice    `json:"overflow,omitempty"`
	Missed                *MissedInstants    `json:"missed,omitempty"`
	Rows                  []Row              `json:"rows,omitempty"`
	OccurrenceKeys        []OccurrenceKeyRef `json:"occurrence_keys,omitempty"`
	Untrusted             bool               `json:"untrusted,omitempty"`
	RetrievalHandle       string             `json:"retrieval_handle,omitempty"`
	RetainedBodyHandle    string             `json:"retained_body_handle,omitempty"`
	VisibilityFingerprint string             `json:"visibility_fingerprint,omitempty"`
	RecipientSessionID    string             `json:"recipient_session_id,omitempty"`
	RecipientOwnerID      string             `json:"recipient_owner_id,omitempty"`
	CapturedBootID        string             `json:"captured_boot_id,omitempty"`
	PresentationClass     PresentationClass  `json:"presentation_class"`
	PresentationID        string             `json:"presentation_id,omitempty"`
	CausalWatchIDs        []string           `json:"causal_watch_ids,omitempty"`
	DeliveredAt           time.Time          `json:"delivered_at"`
}

// RetentionCounts keeps the four loss counts strictly separate (SD21 §13).
type RetentionCounts struct {
	SourceRowsEvicted int64 `json:"source_rows_evicted"`
	MatchesCompacted  int64 `json:"matches_compacted"`
	MatchesGapped     int64 `json:"matches_gapped"`
	DeliveriesDropped int64 `json:"deliveries_dropped"`
	OutputBytesLost   int64 `json:"output_bytes_lost"`
}

// AdvanceEvent signals a source, visibility, or catalog change to the engine.
type AdvanceEvent struct {
	Kind             AdvanceKind
	Store            StoreKey
	Revision         int64
	VisibilityReason VisibilityReason
	NewRoute         *RouteContext
	CatalogVersion   int64
	CausalWatchIDs   []string
	// ProjectID and SessionID limit an advance to one project or session;
	// empty reaches all.
	ProjectID, SessionID string
}
