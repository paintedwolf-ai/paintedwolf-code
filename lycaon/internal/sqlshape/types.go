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

// Known reports whether t is a transition that a watch can select.
func (t Transition) Known() bool { return slices.Contains(allTransitions, t) }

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
	// ContractSnapshot is a store in memory that is read together with the host
	// store, as of one moment.
	ContractSnapshot SourceContract = "snapshot"
	ContractClock    SourceContract = "clock"
)

// InMemory reports whether the store counts its revisions within one run of the
// app and announces them itself.
func (c SourceContract) InMemory() bool { return c == ContractObserved || c == ContractSnapshot }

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
	RefusalInvalidSQL           RefusalReason = "invalid_sql"
	RefusalUnknownObject        RefusalReason = "unknown_object"
	RefusalUnknownDatabase      RefusalReason = "unknown_database"
	RefusalFilterRequired       RefusalReason = "filter_required"
	RefusalQueryFails           RefusalReason = "query_fails"
	RefusalWrites               RefusalReason = "writes"
	RefusalNoChangeSource       RefusalReason = "no_change_source"
	RefusalRelationNotWatchable RefusalReason = "relation_not_watchable"
	RefusalRelationRemoved      RefusalReason = "relation_removed"
	RefusalKindRequired         RefusalReason = "kind_required"
	// RefusalKindUnread refuses a statement in a form whose kinds cannot be read here.
	RefusalKindUnread            RefusalReason = "kind_unread"
	RefusalFeedsOwnDelivery      RefusalReason = "feeds_own_delivery"
	RefusalTempObject            RefusalReason = "temp_object"
	RefusalCrossDatabase         RefusalReason = "cross_database"
	RefusalUndeclaredFunction    RefusalReason = "undeclared_function"
	RefusalScopeOutlivesRelation RefusalReason = "scope_outlives_relation"
	RefusalImmutableSource       RefusalReason = "immutable_source"
	RefusalPreviewSource         RefusalReason = "preview_source"
	RefusalParameters            RefusalReason = "parameters"
	RefusalColumnNotApplicable   RefusalReason = "column_not_applicable"
	RefusalSnapshotScopedID      RefusalReason = "snapshot_scoped_id"
	RefusalClockDependent        RefusalReason = "clock_dependent"
	RefusalTargetUnbound         RefusalReason = "target_unbound"
	RefusalNeverDue              RefusalReason = "never_due"
	RefusalTimeShape             RefusalReason = "time_shape"
	RefusalOccurrenceSource      RefusalReason = "occurrence_source"
	RefusalSinceUnsupported      RefusalReason = "since_unsupported"
	RefusalOccurrenceShape       RefusalReason = "occurrence_shape"
	RefusalOrderSensitive        RefusalReason = "order_sensitive"
	// RefusalSubqueryRows refuses a subquery used as one value whose first row is not certain.
	RefusalSubqueryRows RefusalReason = "subquery_rows"
	// RefusalUnreadRows refuses a statement whose rows cannot be read here.
	RefusalUnreadRows       RefusalReason = "unread_rows"
	RefusalUnprovable       RefusalReason = "unprovable"
	RefusalNondeterministic RefusalReason = "nondeterministic"
	RefusalUnstableOrder    RefusalReason = "unstable_order"
	RefusalTransitionKey    RefusalReason = "transition_key"
	RefusalBudget           RefusalReason = "budget"
	// RefusalRecordsUnavailable refuses a query whose records the host cannot
	// read now.
	RefusalRecordsUnavailable RefusalReason = "records_unavailable"
)

// refusalPrecedence orders overlapping refusals, first match wins.
var refusalPrecedence = []RefusalReason{
	RefusalInvalidSQL,
	RefusalUnknownObject,
	RefusalUnknownDatabase,
	RefusalFilterRequired,
	RefusalQueryFails,
	RefusalWrites,
	RefusalNoChangeSource,
	RefusalRelationNotWatchable,
	RefusalRelationRemoved,
	RefusalRecordsUnavailable,
	RefusalKindRequired,
	RefusalKindUnread,
	RefusalFeedsOwnDelivery,
	RefusalTempObject,
	RefusalCrossDatabase,
	RefusalUndeclaredFunction,
	RefusalScopeOutlivesRelation,
	RefusalImmutableSource,
	RefusalPreviewSource,
	RefusalParameters,
	RefusalColumnNotApplicable,
	RefusalSnapshotScopedID,
	RefusalClockDependent,
	RefusalTimeShape,
	RefusalTargetUnbound,
	RefusalNeverDue,
	RefusalOccurrenceSource,
	RefusalSinceUnsupported,
	RefusalOccurrenceShape,
	RefusalOrderSensitive,
	RefusalSubqueryRows,
	RefusalUnreadRows,
	RefusalUnprovable,
	RefusalNondeterministic,
	RefusalUnstableOrder,
	RefusalTransitionKey,
	RefusalBudget,
}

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
	Limit          string             `json:"limit,omitempty"`
	SinceOptions   []Since            `json:"since_options,omitempty"`
	// Until is the end of the time in which a generated relation has no row.
	Until string `json:"until,omitempty"`
	// SQLError is the kind of the error or its code, never the text of an engine.
	SQLError   string `json:"sql_error,omitempty"`
	Suggestion string `json:"suggestion,omitempty"`
}

func (r *Refusal) Error() string {
	if r == nil {
		return ""
	}
	if r.Relation != "" {
		return fmt.Sprintf("query cannot be watched (%s: %s)", r.Reason, r.Relation)
	}
	if r.SQLError != "" {
		return fmt.Sprintf("query cannot be watched (%s: %s)", r.Reason, r.SQLError)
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
	Column string `json:"column"`
}

// KeySpec declares one unique key on a relation.
type KeySpec struct {
	Columns    []string      `json:"columns"`
	Stability  KeyStability  `json:"stability"`
	Disclosure KeyDisclosure `json:"disclosure"`
}

// KindSpec describes one kind value of a question relation (tasks, events, requirements).
type KindSpec struct {
	Kind string `json:"kind"`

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

	CoalesceNewest   bool
	OccurrenceKey    string
	EpochColumn      string
	SinceOpen        *SinceOpenSpec
	Keys             []KeySpec
	SnapshotScoped   []string
	ClockColumns     []ClockColumnSpec
	IntegerColumns   []string
	OneRow           bool // it never has more than one row
	QuestionRelation bool
	Kinds            map[string]KindSpec
	Columns          []string
}

// DeliveryEffect identifies a relation written by a delivery.
type DeliveryEffect struct {
	Relation string
}

// CatalogView supplies catalog facts to the analyzer without coupling sqlshape
// to storage or relation-reader implementations.
type CatalogView interface {
	LookupRelation(schema, name string) (RelationSpec, bool)
	// DeliveryEffects returns the relations written by deliveries to destination.
	DeliveryEffects(destination string) []DeliveryEffect
}

// SinceOpenSpec names the occurrences that a watch from the open ones replays:
// those of EventKind whose StateKey is the key of a StateRelation row in OpenState.
type SinceOpenSpec struct {
	EventKind     string
	StateKey      string
	StateRelation string
	OpenState     string
}

func (spec RelationSpec) SinceOptions() []Since {
	out := []Since{SinceStart}
	if !spec.Generated {
		out = append(out, SinceRetained)
	}
	if spec.SinceOpen != nil {
		out = append(out, SinceOpen)
	}
	return out
}

// IDKey names one bound ID of a question relation.
func IDKey(relation string, id ParamValue) string { return relation + ":" + FormatSQLLiteral(id) }

// AuthorizerFacts holds the structured facts SQLite's authorizer reported while
// preparing the statement (judgment 1: May it run?).
type AuthorizerFacts struct {
	IDKinds  map[string]string
	Compiled bool
	// Stopped marks a statement whose compilation ended at a read or a function
	// that Withheld or Functions names, so the rest of its reads is not known.
	Stopped bool
	// Refused says why compilation ended. It is nil for a statement that compiled.
	Refused     *Refusal
	Reads       []AuthorizerRead
	Functions   []string
	TempObjects []string
	Schemas     []string
	Withheld    []string
	// Unserved are the relations read that no owner serves at the moment. That
	// says nothing about whether the recipient may read them.
	Unserved []string
	Removed  []string
	// Redefined names saved tables and views whose definition differs from the one the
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
	Database string `json:"database"` // the key of the database that holds it
	View     bool   `json:"view,omitempty"`
	// Digest identifies a view's definition. It is empty for a table.
	Digest  string            `json:"digest,omitempty"`
	Keys    [][]string        `json:"keys,omitempty"`
	Columns map[string]string `json:"columns,omitempty"`
	// Earlier databases can acquire a table that shadows an attached one.
	Earlier []string `json:"earlier,omitempty"`
}

func (o SavedObject) spec() RelationSpec {
	spec := RelationSpec{
		Name: o.Name, DatabaseClass: "root", Watchable: true, Kind: RelationState, RevisionScope: ScopeSession,
		RevisionInputs: []RevisionInput{{Database: o.Database, Store: UserDataStore, Contract: ContractTransactional}},
	}
	for _, key := range o.Earlier {
		spec.RevisionInputs = append(spec.RevisionInputs, RevisionInput{Database: key, Store: UserDataStore, Contract: ContractTransactional})
	}
	for name := range o.Columns {
		spec.Columns = append(spec.Columns, name)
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
	Relation string     `json:"relation"`
	Column   string     `json:"column"`
	Op       string     `json:"op"`
	Value    ParamValue `json:"value"`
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
	ReAdmission    bool
	ExpectedParams int // if > 0, overrides placeholder count check when already counted
	Saved          SavedStatement
}

// SavedStatement pins how a statement resolved its saved objects and wakes.
type SavedStatement struct {
	Objects []SavedObject   `json:"objects,omitempty"`
	Inputs  []RevisionInput `json:"inputs,omitempty"`
}

// Analysis is the typed result of an admitted subscription statement.
type Analysis struct {
	SinceOptions     []Since
	NormalizedSQL    string
	EvaluatedSQL     string // augmented with seq, epoch for occurrence mode when omitted
	Mode             Mode
	ReadRelations    []string
	ReadColumns      map[string][]string
	FixedKinds       map[string][]string // question relation -> fixed kinds
	BoundIDs         map[string][]ParamValue
	RevisionInputs   []RevisionInput
	ClockComparisons []ClockComparison
	HasClockInput    bool
	KeyColumns       []string
	KeyStability     KeyStability
	KeyDisclosure    KeyDisclosure
	Transitions      []Transition
	// RowsHold says that each row found in a part of the records is also a row of
	// the whole answer, so it may be told although others could not be read.
	RowsHold      bool
	Generated     string
	GeneratedZone string
}
