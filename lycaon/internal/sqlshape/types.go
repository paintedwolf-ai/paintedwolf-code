// Package sqlshape analyzes SQL statements for query subscriptions and
// one-shot records reads. It is a pure leaf importable by watch, howl, and
// app packages without creating domain import cycles.
package sqlshape

import (
	"fmt"
	"slices"
)

// Mode is one of the three subscription evaluation modes.
type Mode string

const (
	ModeSatisfied  Mode = "satisfied"
	ModeChange     Mode = "change"
	ModeOccurrence Mode = "occurrence"
)

// Since controls the starting watermark for occurrence subscriptions.
type Since string

const (
	SinceStart    Since = "start"
	SinceRetained Since = "retained"
	SinceOpen     Since = "open"
)

// Transition names a typed change-mode transition.
type Transition string

const (
	TransitionAdded          Transition = "added"
	TransitionRemoved        Transition = "removed"
	TransitionUpdated        Transition = "updated"
	TransitionBecameEmpty    Transition = "became_empty"
	TransitionBecameNonEmpty Transition = "became_non_empty"
)

// allTransitions is the default set when --on is omitted in change mode.
var allTransitions = []Transition{
	TransitionAdded,
	TransitionRemoved,
	TransitionUpdated,
	TransitionBecameEmpty,
	TransitionBecameNonEmpty,
}

// defaultKeylessTransitions is the default set when --key is omitted in change mode.
var defaultKeylessTransitions = []Transition{
	TransitionAdded,
	TransitionRemoved,
	TransitionBecameEmpty,
	TransitionBecameNonEmpty,
}

// SourceContract declares how a backing store publishes revisions.
type SourceContract string

const (
	ContractTransactional SourceContract = "transactional"
	ContractObserved      SourceContract = "observed"
	ContractClock         SourceContract = "clock"
)

// ClockKind identifies whether a clock column reads wall or monotonic time.
type ClockKind string

const (
	ClockWall      ClockKind = "wall"
	ClockMonotonic ClockKind = "monotonic"
)

// RevisionScope is the visibility/ordering scope of a watchable relation.
type RevisionScope string

const (
	ScopeSession       RevisionScope = "session"
	ScopeParentSession RevisionScope = "parent_session"
	ScopeProject       RevisionScope = "project"
)

// RelationKind distinguishes current-state relations from append-only occurrence logs.
type RelationKind string

const (
	RelationState      RelationKind = "state"
	RelationOccurrence RelationKind = "occurrence"
)

// KeyStability marks whether a declared unique key survives unrelated edits.
type KeyStability string

const (
	KeyStable     KeyStability = "stable"
	KeyPositional KeyStability = "positional"
)

// KeyDisclosure controls whether key values may be retained to report removals.
type KeyDisclosure string

const (
	KeyDisclosureRetained KeyDisclosure = "retained"
	KeyDisclosureHashed   KeyDisclosure = "hashed"
)

// NonWatchableReason is the catalog reason a relation cannot be watched.
type NonWatchableReason string

const (
	NonWatchableFeedsDelivery NonWatchableReason = "feeds_delivery"
	NonWatchableHistory       NonWatchableReason = "history"
	NonWatchableHostOperation NonWatchableReason = "host_operation"
	NonWatchableWithheld      NonWatchableReason = "withheld"
	NonWatchableUndeclared    NonWatchableReason = "undeclared"
)

// RefusalReason is the closed set of WATCH_QUERY_UNWATCHABLE refusal reasons.
type RefusalReason string

const (
	RefusalInvalidSQL            RefusalReason = "invalid_sql"
	RefusalNoChangeSource        RefusalReason = "no_change_source"
	RefusalRelationNotWatchable  RefusalReason = "relation_not_watchable"
	RefusalRelationRemoved       RefusalReason = "relation_removed"
	RefusalKindRequired          RefusalReason = "kind_required"
	RefusalTargetUnbound         RefusalReason = "target_unbound"
	RefusalFeedsOwnDelivery      RefusalReason = "feeds_own_delivery"
	RefusalTempObject            RefusalReason = "temp_object"
	RefusalCrossDatabase         RefusalReason = "cross_database"
	RefusalUndeclaredFunction    RefusalReason = "undeclared_function"
	RefusalScopeOutlivesRelation RefusalReason = "scope_outlives_relation"
	RefusalImmutableSource       RefusalReason = "immutable_source"
	RefusalPreviewSource         RefusalReason = "preview_source"
	RefusalParameters            RefusalReason = "parameters"
	RefusalTargetNotPermitted    RefusalReason = "target_not_permitted"
	RefusalColumnNotApplicable   RefusalReason = "column_not_applicable"
	RefusalSnapshotScopedID      RefusalReason = "snapshot_scoped_id"
	RefusalClockDependent        RefusalReason = "clock_dependent"
	RefusalTimeShape             RefusalReason = "time_shape"
	RefusalNeverDue              RefusalReason = "never_due"
	RefusalOccurrenceSource      RefusalReason = "occurrence_source"
	RefusalOccurrenceShape       RefusalReason = "occurrence_shape"
	RefusalOrderSensitive        RefusalReason = "order_sensitive"
	RefusalUnprovable            RefusalReason = "unprovable"
	RefusalNondeterministic      RefusalReason = "nondeterministic"
	RefusalUnstableOrder         RefusalReason = "unstable_order"
	RefusalTransitionKey         RefusalReason = "transition_key"
	RefusalBudget                RefusalReason = "budget"
)

// refusalPrecedence orders overlapping refusals, first match wins.
var refusalPrecedence = []RefusalReason{
	RefusalInvalidSQL,
	RefusalNoChangeSource,
	RefusalRelationNotWatchable,
	RefusalRelationRemoved,
	RefusalKindRequired,
	RefusalTargetUnbound,
	RefusalFeedsOwnDelivery,
	RefusalTempObject,
	RefusalCrossDatabase,
	RefusalUndeclaredFunction,
	RefusalScopeOutlivesRelation,
	RefusalImmutableSource,
	RefusalPreviewSource,
	RefusalParameters,
	RefusalTargetNotPermitted,
	RefusalColumnNotApplicable,
	RefusalSnapshotScopedID,
	RefusalClockDependent,
	RefusalTimeShape,
	RefusalNeverDue,
	RefusalOccurrenceSource,
	RefusalOccurrenceShape,
	RefusalOrderSensitive,
	RefusalUnprovable,
	RefusalNondeterministic,
	RefusalUnstableOrder,
	RefusalTransitionKey,
	RefusalBudget,
}

// RefusalReasons lists every refusal in precedence order.
func RefusalReasons() []RefusalReason { return slices.Clone(refusalPrecedence) }

// RefusalRank returns the precedence rank of r (lower wins).
func RefusalRank(r RefusalReason) int {
	for i, candidate := range refusalPrecedence {
		if candidate == r {
			return i
		}
	}
	return len(refusalPrecedence)
}

// Refusal is a structured admission refusal carrying WATCH_QUERY_UNWATCHABLE.
// It carries typed facts only; packs own all user- and model-facing prose.
type Refusal struct {
	Reason         RefusalReason      `json:"reason"`
	Relation       string             `json:"relation,omitempty"`
	CatalogReason  NonWatchableReason `json:"catalog_reason,omitempty"`
	Column         string             `json:"column,omitempty"`
	Function       string             `json:"function,omitempty"`
	Kind           string             `json:"kind,omitempty"`
	ExpectedParams int                `json:"expected_params,omitempty"`
	GotParams      int                `json:"got_params,omitempty"`
	HorizonDays    int                `json:"horizon_days,omitempty"`
	Suggestion     string             `json:"suggestion,omitempty"`
}

func (r *Refusal) Error() string {
	if r == nil {
		return ""
	}
	if r.Relation != "" {
		return fmt.Sprintf("query cannot be watched (%s: %s)", r.Reason, r.Relation)
	}
	return fmt.Sprintf("query cannot be watched (%s)", r.Reason)
}

// RevisionInput declares one store or table backing a watchable relation.
type RevisionInput struct {
	Database string `json:"database,omitempty"`
	// Root is the project root of Database, for an observed input that is read
	// through a root database.
	Root     string         `json:"root,omitempty"`
	Store    string         `json:"store"`
	Table    string         `json:"table,omitempty"`
	Contract SourceContract `json:"contract"`
}

// ClockColumnSpec declares a column whose value is computed from the host clock.
type ClockColumnSpec struct {
	Column              string    `json:"column"`
	Clock               ClockKind `json:"clock"`
	StoredInstantColumn string    `json:"stored_instant_column,omitempty"`
}

// KeySpec declares one unique key on a relation.
type KeySpec struct {
	Columns    []string      `json:"columns"`
	Stability  KeyStability  `json:"stability"`
	Disclosure KeyDisclosure `json:"disclosure"`
}

// KindSpec describes one kind value of a question relation (tasks, events, requirements).
type KindSpec struct {
	Kind                string          `json:"kind"`
	Roles               []string        `json:"roles,omitempty"`
	RevisionInputs      []RevisionInput `json:"revision_inputs,omitempty"`
	ApplicableColumns   map[string]bool `json:"applicable_columns,omitempty"`
	InapplicableColumns []string        `json:"inapplicable_columns,omitempty"`
}

// RelationSpec holds the catalog watch metadata for one relation.
type RelationSpec struct {
	Name               string
	DatabaseClass      string // "records" or "root"
	Watchable          bool
	NonWatchableReason NonWatchableReason
	Alternative        string
	Immutable          bool
	PreviewSource      bool
	Kind               RelationKind
	RevisionScope      RevisionScope
	RevisionInputs     []RevisionInput
	Generated          bool
	SubscriptionScoped bool
	CoalesceNewest     bool
	OccurrenceKey      string
	EpochColumn        string
	SupportsSinceOpen  bool
	Keys               []KeySpec
	SnapshotScoped     []string
	ClockColumns       []ClockColumnSpec
	IntegerColumns     []string
	RequiresTarget     bool
	TargetColumn       string
	QuestionRelation   bool
	Kinds              map[string]KindSpec
	Columns            []string
}

// TargetCheckResult reports whether a bound target is permitted for a relation.
type TargetCheckResult struct {
	Permitted bool
	Detail    string
}

// DeliveryEffect identifies a relation (and optional kind) written by a delivery.
type DeliveryEffect struct {
	Relation string
	Kind     string
}

// CatalogView supplies catalog facts to the analyzer without coupling sqlshape
// to storage or relation-reader implementations.
type CatalogView interface {
	LookupRelation(schema, name string) (RelationSpec, bool)
	// ResolveIDKind resolves an `id = ?` bound value on a question relation to its kind.
	// Returning ("", false) signals target_unbound.
	ResolveIDKind(relation string, id ParamValue) (string, bool)
	// CheckTarget validates a bound target for relations requiring named targets.
	CheckTarget(relation string, target ParamValue) TargetCheckResult
	// DeliveryEffects returns the relations/kinds written by deliveries to destination.
	DeliveryEffects(destination string) []DeliveryEffect
	// ValidateCalendarNeverDue reports whether a calendar query has any due instant
	// within the watch horizon; optional (nil or returning true admits).
	HasCalendarDueInstant(predicates []CalendarPredicate, horizonDays int) bool
}

// CalendarPredicate captures one column equality/predicate on a generated calendar relation.
type CalendarPredicate struct {
	Column string
	Op     string
	Value  ParamValue
}

// AuthorizerFacts holds the structured facts SQLite's authorizer reported while
// preparing the statement (judgment 1: May it run?).
type AuthorizerFacts struct {
	Compiled     bool
	CompileError string
	Reads        []AuthorizerRead
	Functions    []string
	TempObjects  []string
	Schemas      []string
	Withheld     []string
	Removed      []string
	// Redefined names saved views whose definition differs from the one the
	// statement was admitted with.
	Redefined []string
	// Saved are the recipient's own tables and views among Reads.
	Saved []SavedObject
	// Roots maps each root database, as the statement names it, to its project
	// root.
	Roots map[string]string
}

// UserDataStore is the store of a root database's saved tables and views. One
// commit advances the revision of the whole database.
const UserDataStore = "user_data"

// SavedObject is one of the recipient's own tables or views in a root database.
type SavedObject struct {
	Schema   string `json:"schema"`
	Name     string `json:"name"`
	Database string `json:"database"` // the entry name of the database that holds it
	View     bool   `json:"view,omitempty"`
	// Digest identifies a view's definition. It is empty for a table.
	Digest string     `json:"digest,omitempty"`
	Keys   [][]string `json:"-"` // column sets that identify one row
}

func (o SavedObject) spec() RelationSpec {
	spec := RelationSpec{
		Name: o.Name, DatabaseClass: "root", Watchable: true, Kind: RelationState, RevisionScope: ScopeSession,
		RevisionInputs: []RevisionInput{{Database: o.Database, Store: UserDataStore, Contract: ContractTransactional}},
	}
	for _, columns := range o.Keys {
		spec.Keys = append(spec.Keys, KeySpec{Columns: columns, Stability: KeyStable, Disclosure: KeyDisclosureRetained})
	}
	return spec
}

// AuthorizerRead is one (schema, relation, column) reported by SQLITE_READ.
type AuthorizerRead struct {
	Schema   string
	Relation string
	Column   string
}

// ClockComparison is one admitted clock comparison recorded by the analyzer.
type ClockComparison struct {
	Relation            string     `json:"relation"`
	Column              string     `json:"column"`
	Op                  string     `json:"op"`
	Value               ParamValue `json:"value"`
	Clock               ClockKind  `json:"clock"`
	StoredInstantColumn string     `json:"stored_instant_column,omitempty"`
}

// AnalyzeRequest is the complete input to Analyze.
type AnalyzeRequest struct {
	SQL            string
	Database       string
	Attached       map[string]string // alias -> database operand
	Mode           Mode
	On             []Transition
	Keys           []string
	Since          Since
	Params         []ParamValue
	Standing       bool
	Destination    string
	HorizonDays    int
	ReAdmission    bool
	ExpectedParams int // if > 0, overrides placeholder count check when already counted
	// Saved are the saved objects a registered statement was admitted with.
	Saved []SavedObject
}

// Analysis is the typed result of an admitted subscription statement.
type Analysis struct {
	NormalizedSQL       string
	EvaluatedSQL        string // augmented with seq, epoch for occurrence mode when omitted
	Mode                Mode
	StrictTier          bool
	ReadRelations       []string
	ReadColumns         map[string][]string
	FixedKinds          map[string][]string // question relation -> fixed kinds
	BoundTargets        map[string][]ParamValue
	BoundIDs            map[string][]ParamValue
	RevisionInputs      []RevisionInput
	ClockComparisons    []ClockComparison
	HasClockInput       bool
	KeyColumns          []string
	KeyStability        KeyStability
	KeyDisclosure       KeyDisclosure
	Transitions         []Transition
	OccurrenceKeyAdded  bool
	BranchCount         int
	BranchReadRelations [][]string
	OrderByColumns      []string
	HasLimit            bool
	ProjectedColumns    []string
	CalendarPredicates  []CalendarPredicate
}
