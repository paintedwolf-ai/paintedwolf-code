// Package queryengine implements the shared SQL query subscription engine
// for agent wait/subscribe builtins and standing watches.
package queryengine

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
)

const (
	MaxGeneratedDays  = 400
	MaxEvaluationRows = 10_000
	// OccurrencePageSize is how many occurrences one evaluation reads.
	OccurrencePageSize    = 1_000
	MaxConcurrentAgentPer = 2
	MaxConsecutiveSQLFail = 3
	// MaxLiveSubscriptions is how many live subscriptions one session may hold.
	MaxLiveSubscriptions = 8
	// MaxFireBytes bounds the rows of one fire. A larger single row is told alone.
	MaxFireBytes = 1 << 20
	// MaxUnreadBytes is where the rows of a session's unread fires stop its
	// subscriptions from collecting more until some are read.
	MaxUnreadBytes = 8 << 20
	// RetainedRowsLifetime is how long the rows of a fire are kept.
	RetainedRowsLifetime = 7 * 24 * time.Hour
)

// retryDelays is the backoff of an evaluation that failed.
var retryDelays = [...]time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second}

// StoreKey uniquely identifies one entry in a subscription's position vector.
type StoreKey struct {
	Root     string `json:"root,omitempty"`
	Database string `json:"database,omitempty"`
	Store    string `json:"store"`
	Table    string `json:"table,omitempty"`
}

// KeyOf returns the entry in a position vector of what an input reads.
func KeyOf(input sqlshape.RevisionInput) StoreKey {
	return StoreKey{Root: input.Root, Database: input.Database, Store: input.Store, Table: input.Table}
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

// MovedSince reports whether a store of v may have changed since other was read.
// Of a store that other does not name nothing is known, such as one in memory
// after a restart.
func (v PositionVector) MovedSince(other PositionVector) bool {
	for k, rev := range v.Entries {
		if before, known := other.Entries[k]; !known || rev > before {
			return true
		}
	}
	return false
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
	AdvanceObserved AdvanceKind = "observed"
)

// SubscriptionState is the lifecycle state of a query subscription.
type SubscriptionState string

const (
	StateReconciling            SubscriptionState = "reconciling"
	StateWaitingForCompleteness SubscriptionState = "waiting_for_completeness"
	StateArmed                  SubscriptionState = "armed"
	StateTerminal               SubscriptionState = "terminal"
)

// TerminalReason is the closed set of WATCH_TERMINAL reasons.
type TerminalReason string

const (
	TerminalCompleted         TerminalReason = "completed"
	TerminalExpired           TerminalReason = "expired"
	TerminalCanceled          TerminalReason = "canceled"
	TerminalAuthorityLost     TerminalReason = "authority_lost"
	TerminalDefinitionChanged TerminalReason = "definition_changed"
	TerminalRelationRemoved   TerminalReason = "relation_removed"
	TerminalBudget            TerminalReason = "budget"
	TerminalSQLError          TerminalReason = "sql_error"
	// TerminalSessionStopped is the end that a person's stop of the session gives.
	TerminalSessionStopped TerminalReason = "session_stopped"
	// TerminalUnreadable ends a subscription whose stored state does not decode.
	TerminalUnreadable TerminalReason = "stored_state_unreadable"
)

// losesRead reports whether the session may no longer read what a subscription
// that ends for this reason read. Every fire that no message shows is taken back.
func (r TerminalReason) losesRead() bool {
	return r == TerminalAuthorityLost || r == TerminalRelationRemoved || r == TerminalDefinitionChanged
}

// withdrawsFires reports whether the fires that are not offered yet are taken
// back: the subscription was stopped, or its session may no longer read them.
func (r TerminalReason) withdrawsFires() bool { return r == TerminalCanceled || r.losesRead() }

// DeliveryReason is the typed reason on a DeliveryEnvelope.
type DeliveryReason string

const (
	DeliveryChanged      DeliveryReason = "changed"
	DeliverySatisfied    DeliveryReason = "satisfied"
	DeliveryOccurrences  DeliveryReason = "occurrences"
	DeliveryEpochReset   DeliveryReason = "epoch_reset"
	DeliveryOverflow     DeliveryReason = "overflow"
	DeliveryBasisChanged DeliveryReason = "basis_changed"
	// DeliveryFirstAnswer tells that a watch for changes began without an answer
	// to compare with, that its sources changed meanwhile, and from when on it
	// tells changes.
	DeliveryFirstAnswer DeliveryReason = "first_answer"
	// DeliveryIncomplete tells that a watch can no longer read all that its
	// answer needs.
	DeliveryIncomplete DeliveryReason = "incomplete"
	DeliveryTerminal   DeliveryReason = "terminal"
)

// EvalErrorCode distinguishes budget vs runtime SQL errors.
type EvalErrorCode string

const (
	EvalErrBudget   EvalErrorCode = "budget"
	EvalErrSQLError EvalErrorCode = "sql_error"
)

// EvalError is returned by SourceEvaluator.Evaluate on budget or SQL failure.
type EvalError struct {
	Code    EvalErrorCode
	Limit   string // the budget that ran out, such as "rows"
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
}

// size is what the values of the row take when they are stored or printed.
func (r Row) size() int64 {
	encoded, _ := json.Marshal(r.Values)
	return int64(len(encoded))
}

// withoutContent keeps what names an occurrence and drops what it says, which is
// not stored with a subscription.
func (r Row) withoutContent() Row {
	r.Values, r.Untrusted = nil, false
	return r
}

// Gap names a relation that a read did not return every row of, and why.
type Gap struct {
	Relation recordrelations.Name             `json:"relation"`
	Reason   recordrelations.IncompleteReason `json:"reason"`
}

// Undecided says why the last look of a subscription gave no answer.
type Undecided struct {
	Incomplete []Gap `json:"incomplete,omitempty"`
	// InputsChanging says that the sources changed while they were read.
	InputsChanging bool `json:"inputs_changing,omitempty"`
}

// EvalSnapshot is the result of evaluating a subscription at one read basis.
type EvalSnapshot struct {
	keyed    KeyedMap
	byKey    map[[32]byte]Row
	Columns  []string
	Rows     []Row
	Complete bool
	// RowsHold says that each row is one of the whole answer, also when the
	// snapshot is not complete.
	RowsHold bool
	// Gaps say why the snapshot is not complete.
	Gaps                  []Gap
	Position              PositionVector
	VisibilityFingerprint string
	ViewDigests           map[string]string
	AttachmentIDs         map[string]string
	WallClock             time.Time
	// Occurrence metadata at this snapshot.
	OccurrenceEpoch string
	// Stands says that a write during the read leaves the snapshot true: it was
	// read from one state of the host store, or a write can only add later rows.
	Stands              bool
	OldestRetainedSeq   int64
	LatestOccurrenceSeq int64
	HasMorePages        bool
	// ClockValues holds every value of the clock columns the statement compares,
	// also those of rows that its other conditions leave out.
	ClockValues []ClockValue
	// NextGenerated is when a generated relation next has a row of the
	// statement. Without one, GeneratedUntil is how far the search went.
	NextGenerated  time.Time
	GeneratedUntil time.Time
}

// ClockValue is one value of a clock column, read at the snapshot's WallClock.
type ClockValue struct {
	Relation string
	Column   string
	Ms       int64
}

// countsFromFire reports whether the value is the time since the registration or
// the last fire.
func (v ClockValue) countsFromFire() bool {
	return strings.EqualFold(v.Relation[strings.LastIndex(v.Relation, ".")+1:], string(recordrelations.Elapsed))
}

// decides reports whether the snapshot says if the condition holds. Rows that
// were found prove that it does; finding none proves nothing while some could
// not be read.
func (s EvalSnapshot) decides() bool { return s.Complete || s.RowsHold && len(s.Rows) > 0 }

// awaitsSource reports whether a later look may read more although nothing
// changes.
func (s EvalSnapshot) awaitsSource() bool {
	return slices.ContainsFunc(s.Gaps, func(g Gap) bool { return g.Reason.Passes() })
}

// OccurrenceWatermark captures an occurrence relation's state at registration.
type OccurrenceWatermark struct {
	Epoch             string
	LatestSeq         int64
	OldestRetainedSeq int64
	OpenSeqs          []int64 // for --since open
}

// RouteContext identifies the recipient's authority and visibility scope.
type RouteContext struct {
	ProjectID             string
	SessionID             string
	OwnerID               string
	Role                  string
	VisibilityFingerprint string
	RootID                string
	BaselineID            string
	IncludedResults       []string
}

// SourceEvaluator is the Go interface bridging the subscription engine to
// SQLite execution and the relation readers.
type SourceEvaluator interface {
	Authorize(ctx context.Context, route RouteContext, req sqlshape.AnalyzeRequest) (sqlshape.AuthorizerFacts, error)
	// OpenWatermark opens the sources a registration watermark reads.
	OpenWatermark(ctx context.Context, route RouteContext, req sqlshape.AnalyzeRequest, analysis *sqlshape.Analysis) (WatermarkSource, error)
	Evaluate(ctx context.Context, route RouteContext, sub *Subscription) (EvalSnapshot, error)
	ValidateBasis(ctx context.Context, route RouteContext, snap EvalSnapshot) (bool, error)
}

// WatermarkSource reads one registration watermark.
type WatermarkSource interface {
	Read(ctx context.Context) (PositionVector, OccurrenceWatermark, error)
	Close() error
}

// HostKeyProvider supplies the host watch root key from the credential store.
// It is never persisted beside row hashes.
type HostKeyProvider interface {
	HostWatchKey(ctx context.Context) ([]byte, error)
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

// OverflowNotice reports source rows evicted before they were told. The gap
// spans the lost ones; some of the others in it may have been told.
type OverflowNotice struct {
	Epoch        string `json:"epoch"`
	GapFirstSeq  int64  `json:"gap_first_seq"`
	GapLastSeq   int64  `json:"gap_last_seq"`
	EligibleLost string `json:"eligible_lost"` // always "unknown"; never reconstructed
}

// MissedInstants summarizes coalesced due instants across downtime.
type MissedInstants struct {
	Count int       `json:"count"`
	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
}

// OccurrenceKeyRef carries durable occurrence key metadata when non-persistable
// row content cannot be persisted across a restart, without fabricating empty
// row shells in DeliveryEnvelope.Rows.
type OccurrenceKeyRef struct {
	Epoch string `json:"epoch,omitempty"`
	Seq   int64  `json:"seq"`
}

// Execer is the transaction that stores rows with the fire they belong to.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// RetainedBodyStore persists screened persistable row payloads through the
// host retained-result store with explicit lifetime.
type RetainedBodyStore interface {
	StoreRetainedRows(ctx context.Context, tx Execer, watchID, refID string, rows []Row, expiresAt time.Time) (handle string, err error)
	LoadRetainedRows(ctx context.Context, handle string) ([]Row, error)
	DeleteRetainedRows(ctx context.Context, handle string) error
}

// DeliveryMode says how a subscription's fires reach the session: with its next
// turn, by starting one, or through the wait that registered it.
type DeliveryMode string

const (
	DeliverCollect DeliveryMode = "collect"
	DeliverWake    DeliveryMode = "wake"
	// DeliverToWait is the mode of a query that a program waits on. A restart ends
	// the program, and the watch with it.
	DeliverToWait DeliveryMode = "wait"
)

// Valid reports whether a caller may choose m.
func (m DeliveryMode) Valid() bool { return m == DeliverCollect || m == DeliverWake }

// PresentationArbiter owns recipient-visible presentation under a stable
// reservation ID so acknowledgement loss after presentation never produces a
// duplicate recipient-visible effect.
type PresentationArbiter interface {
	Present(ctx context.Context, reservationID string, env DeliveryEnvelope) error
	// Hold keeps a fire from every wait while a look decides whether to take it
	// back. The look releases it however it ends: a fire that the store still
	// holds is then offered as before. It returns false when the fire is held
	// already.
	Hold(ctx context.Context, env DeliveryEnvelope) (release func(), ok bool)
	// ForgetWithdrawn drops the rows held in memory for fires of a subscription
	// that the store no longer holds.
	ForgetWithdrawn(ctx context.Context, watchID string)
	// LookAgain wakes the waits on handle: its subscription ended or a fire was
	// withdrawn, so nothing may be left to wait for. It takes no lock that is held
	// while the engine or the store is called.
	LookAgain(handle string)
	// OnRelease adds what runs when a fire of a session is free again.
	OnRelease(func(sessionID string))
}

// DeliveryEnvelope is the structured output of a subscription fire or notice.
type DeliveryEnvelope struct {
	Handle         string         `json:"handle"`
	WatchID        string         `json:"watch_id"`
	StatementHash  string         `json:"statement_hash"`
	Mode           sqlshape.Mode  `json:"mode"`
	Reason         DeliveryReason `json:"reason"`
	TerminalReason TerminalReason `json:"terminal_reason,omitempty"`
	// ExceededLimit names the budget that ended the subscription.
	ExceededLimit string `json:"exceeded_limit,omitempty"`
	PositionToken string `json:"position_token"`
	Complete      bool   `json:"complete"`
	// Incomplete says what could not be read when Complete is false.
	Incomplete []Gap `json:"incomplete,omitempty"`
	// ChangesToldFrom is the time of the answer that later changes are compared
	// with. What changed before it is not told.
	ChangesToldFrom *time.Time `json:"changes_told_from,omitempty"`
	TotalCount      int        `json:"total_count"`
	DeliveredCount  int        `json:"delivered_count"`
	CompactedCount  int        `json:"compacted_count,omitempty"`
	// OmittedCount is how many rows did not fit into the fire.
	OmittedCount int `json:"omitted_count,omitempty"`
	// CollectingStopped says that the session's subscriptions collect nothing more
	// until its unread fires are read.
	CollectingStopped bool               `json:"collecting_stopped,omitempty"`
	EvidenceExpired   bool               `json:"evidence_expired,omitempty"`
	Change            *ChangeDescription `json:"change,omitempty"`
	Overflow          *OverflowNotice    `json:"overflow,omitempty"`
	Missed            *MissedInstants    `json:"missed,omitempty"`
	Columns           []string           `json:"columns,omitempty"`
	Rows              []Row              `json:"rows,omitempty"`
	// RowBytes is the size of the rows as they were made, also once they are gone.
	RowBytes              int64              `json:"-"`
	OccurrenceKeys        []OccurrenceKeyRef `json:"occurrence_keys,omitempty"`
	Untrusted             bool               `json:"untrusted,omitempty"`
	RetainedBodyHandle    string             `json:"retained_body_handle,omitempty"`
	VisibilityFingerprint string             `json:"visibility_fingerprint,omitempty"`
	RecipientSessionID    string             `json:"recipient_session_id,omitempty"`
	RecipientOwnerID      string             `json:"recipient_owner_id,omitempty"`
	CapturedBootID        string             `json:"captured_boot_id,omitempty"`
	PresentationID        string             `json:"presentation_id,omitempty"`
	DeliveredAt           time.Time          `json:"delivered_at"`
}

// AdvanceEvent signals to the engine that a source changed.
type AdvanceEvent struct {
	Kind  AdvanceKind
	Store StoreKey
	// SessionID limits an observed advance to one session; empty reaches all.
	ProjectID, SessionID string
}
