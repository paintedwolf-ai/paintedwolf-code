package queryengine

import (
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
)

// CatalogAdapterOptions configures how RecordRelationsCatalog projects the
// compiled recordrelations catalog (plus SD22/SD24 extra relations and
// delivery_effects) into sqlshape.CatalogView.
type CatalogAdapterOptions struct {
	// Relations overrides recordrelations.All() when non-nil (useful for tests
	// or custom catalog snapshots).
	Relations []recordrelations.Relation
	// ExtraRelations adds relations owned by other modules (e.g. SD22 question
	// and time relations, SD24 root relations) keyed by lowercase relation name.
	ExtraRelations map[string]sqlshape.RelationSpec
	// DeliveryEffects maps destination key ("session_wake", "standing_chat", etc.)
	// to the relations/kinds written when a delivery runs, for static feedback refusal.
	DeliveryEffects map[string][]sqlshape.DeliveryEffect
	// KnownIDResolver resolves an id = ? bound parameter on a question relation
	// to its kind (returns "", false if the ID does not exist -> target_unbound).
	KnownIDResolver func(relation string, id sqlshape.ParamValue) (kind string, exists bool)
	// TargetChecker validates a bound target for relations requiring named targets.
	TargetChecker func(relation string, target sqlshape.ParamValue) sqlshape.TargetCheckResult
	// CalendarDueChecker validates whether a calendar query has a due instant
	// within the watch horizon.
	CalendarDueChecker func(predicates []sqlshape.CalendarPredicate, horizonDays int) bool
	// Reachable filters whether a relation is reachable in the recipient's view.
	// Nil means all catalog relations are reachable.
	Reachable func(rel recordrelations.Relation) bool
}

// RecordRelationsCatalog adapts recordrelations into sqlshape.CatalogView
// without duplicating SD22's relation readers.
type RecordRelationsCatalog struct {
	byName             map[string]sqlshape.RelationSpec
	deliveryEffects    map[string][]sqlshape.DeliveryEffect
	knownIDResolver    func(relation string, id sqlshape.ParamValue) (string, bool)
	targetChecker      func(relation string, target sqlshape.ParamValue) sqlshape.TargetCheckResult
	calendarDueChecker func(predicates []sqlshape.CalendarPredicate, horizonDays int) bool
}

// HostStoreDatabase identifies the host's own store in revision inputs. Every
// managed database that projects host tables shares its revisions, so a watch
// on a project's database wakes on the same commit as one on the records.
const HostStoreDatabase = "host"

var _ sqlshape.CatalogView = (*RecordRelationsCatalog)(nil)

// NewRecordRelationsCatalog builds a sqlshape.CatalogView from the compiled
// recordrelations catalog and opts.
func NewRecordRelationsCatalog(opts CatalogAdapterOptions) *RecordRelationsCatalog {
	rels := opts.Relations
	if rels == nil {
		rels = recordrelations.All()
	}
	byName := make(map[string]sqlshape.RelationSpec, len(rels)+len(opts.ExtraRelations))
	for _, r := range rels {
		if opts.Reachable != nil && !opts.Reachable(r) {
			continue
		}
		byName[strings.ToLower(string(r.Name))] = relationToSpec(r)
	}
	for name, spec := range opts.ExtraRelations {
		byName[strings.ToLower(name)] = spec
	}
	effects := map[string][]sqlshape.DeliveryEffect{}
	for dest, list := range opts.DeliveryEffects {
		effects[dest] = slices.Clone(list)
	}
	return &RecordRelationsCatalog{
		byName:             byName,
		deliveryEffects:    effects,
		knownIDResolver:    opts.KnownIDResolver,
		targetChecker:      opts.TargetChecker,
		calendarDueChecker: opts.CalendarDueChecker,
	}
}

func (c *RecordRelationsCatalog) LookupRelation(_, name string) (sqlshape.RelationSpec, bool) {
	spec, ok := c.byName[strings.ToLower(name)]
	return spec, ok
}

func (c *RecordRelationsCatalog) ResolveIDKind(relation string, id sqlshape.ParamValue) (string, bool) {
	if c.knownIDResolver == nil {
		return "", false
	}
	return c.knownIDResolver(relation, id)
}

func (c *RecordRelationsCatalog) CheckTarget(relation string, target sqlshape.ParamValue) sqlshape.TargetCheckResult {
	if c.targetChecker == nil {
		return sqlshape.TargetCheckResult{Permitted: true}
	}
	return c.targetChecker(relation, target)
}

func (c *RecordRelationsCatalog) DeliveryEffects(destination string) []sqlshape.DeliveryEffect {
	return c.deliveryEffects[destination]
}

func (c *RecordRelationsCatalog) HasCalendarDueInstant(predicates []sqlshape.CalendarPredicate, horizonDays int) bool {
	if c.calendarDueChecker == nil {
		return true
	}
	return c.calendarDueChecker(predicates, horizonDays)
}

func relationToSpec(r recordrelations.Relation) sqlshape.RelationSpec {
	name := string(r.Name)
	spec := sqlshape.RelationSpec{
		Name:          name,
		DatabaseClass: string(r.Database),
		Columns:       slices.Clone(r.Columns),
	}
	if r.Watch == nil {
		spec.Watchable = false
		spec.NonWatchableReason = defaultNonWatchableReason(r)
		return spec
	}
	w := r.Watch
	if w.UnwatchableReason != "" {
		spec.Watchable = false
		spec.NonWatchableReason = sqlshape.NonWatchableReason(w.UnwatchableReason)
		if w.UnwatchableReason == recordrelations.UnwatchablePreviewSource {
			spec.PreviewSource = true
		}
		return spec
	}

	spec.Watchable = true
	spec.Kind = sqlshape.RelationKind(w.Kind)
	spec.RevisionScope = sqlshape.RevisionScope(w.RevisionScope)
	spec.OccurrenceKey = w.OccurrenceKey
	spec.EpochColumn = w.Epoch
	spec.SupportsSinceOpen = w.SinceOpen != nil
	spec.CoalesceNewest = w.Coalesce == "newest"
	spec.SubscriptionScoped = w.SubscriptionScoped
	spec.SnapshotScoped = slices.Clone(w.SnapshotScoped)
	spec.RequiresTarget, spec.TargetColumn = w.Target != "", w.Target

	for _, inp := range w.RevisionInputs {
		spec.RevisionInputs = append(spec.RevisionInputs, revisionInput(inp))
		if inp.Generated {
			spec.Generated = true
		}
		if inp.Contract == recordrelations.WatchContractClock && inp.ClockColumn != "" {
			spec.ClockColumns = append(spec.ClockColumns, sqlshape.ClockColumnSpec{
				Column:              inp.ClockColumn,
				Clock:               sqlshape.ClockKind(inp.ClockKind),
				StoredInstantColumn: inp.StoredInstant,
			})
		}
	}
	for _, k := range w.Keys {
		spec.Keys = append(spec.Keys, sqlshape.KeySpec{
			Columns:    slices.Clone(k.Columns),
			Stability:  sqlshape.KeyStability(k.Stability),
			Disclosure: sqlshape.KeyDisclosure(k.Disclosure),
		})
	}
	if len(w.Kinds) > 0 {
		spec.QuestionRelation = true
		spec.Kinds = make(map[string]sqlshape.KindSpec, len(w.Kinds))
		for _, ke := range w.Kinds {
			var inputs []sqlshape.RevisionInput
			for _, inp := range ke.RevisionInputs {
				inputs = append(inputs, revisionInput(inp))
			}
			spec.Kinds[ke.Kind] = sqlshape.KindSpec{
				Kind:                ke.Kind,
				Roles:               slices.Clone(ke.Roles),
				RevisionInputs:      inputs,
				InapplicableColumns: slices.Clone(ke.InapplicableColumns),
			}
		}
	}
	return spec
}

// revisionInput names the database that owns an input's revisions. An observed
// input keeps the operand it was read through, which the analyzer fills in.
func revisionInput(inp recordrelations.WatchRevisionInput) sqlshape.RevisionInput {
	out := sqlshape.RevisionInput{Store: inp.Store, Table: inp.Table, Contract: sqlshape.SourceContract(inp.Contract)}
	if inp.Contract == recordrelations.WatchContractTransactional {
		out.Database = HostStoreDatabase
	}
	return out
}

func defaultNonWatchableReason(r recordrelations.Relation) sqlshape.NonWatchableReason {
	switch string(r.Name) {
	case "messages", "message_parts", "held_calls", "observations", "diagnostics",
		"watches", "watch_alternatives", "watch_history", "watch_condition_text":
		return sqlshape.NonWatchableFeedsDelivery
	case "scan_accounting":
		return sqlshape.NonWatchableHostOperation
	case "git_commits", "git_commit_files", "verification_inputs", "method_choices":
		return sqlshape.NonWatchableHistory
	}
	if r.Completeness == recordrelations.GitHistory {
		return sqlshape.NonWatchableHistory
	}
	return sqlshape.NonWatchableUndeclared
}

// WatchRelationRow is one row of the watch_relations discovery view (SD21 §5b).
type WatchRelationRow struct {
	Relation          string `json:"relation"`
	Watchable         bool   `json:"watchable"`
	Kind              string `json:"kind,omitempty"`
	RevisionScope     string `json:"revision_scope,omitempty"`
	UnwatchableReason string `json:"unwatchable_reason,omitempty"`
	SupportsSinceOpen bool   `json:"supports_since_open,omitempty"`
	HasClockInput     bool   `json:"has_clock_input,omitempty"`
}

// WatchKeyRow is one row of the watch_keys discovery view (SD21 §5b).
type WatchKeyRow struct {
	Relation   string   `json:"relation"`
	Columns    []string `json:"columns"`
	Stability  string   `json:"stability"`
	Disclosure string   `json:"disclosure"`
}

// WatchRefusalRow is one row of the watch_refusals discovery view (SD21 §5b).
type WatchRefusalRow struct {
	Reason string `json:"reason"`
}

// DiscoverySnapshot returns deterministic rows for watch_relations, watch_keys,
// and watch_refusals from the catalog adapter.
func (c *RecordRelationsCatalog) DiscoverySnapshot() ([]WatchRelationRow, []WatchKeyRow, []WatchRefusalRow) {
	names := make([]string, 0, len(c.byName))
	for name := range c.byName {
		names = append(names, name)
	}
	sort.Strings(names)

	var relRows []WatchRelationRow
	var keyRows []WatchKeyRow
	for _, name := range names {
		spec := c.byName[name]
		hasClock := len(spec.ClockColumns) > 0
		if !hasClock {
			for _, inp := range spec.RevisionInputs {
				if inp.Contract == sqlshape.ContractClock {
					hasClock = true
					break
				}
			}
		}
		relRows = append(relRows, WatchRelationRow{
			Relation:          spec.Name,
			Watchable:         spec.Watchable,
			Kind:              string(spec.Kind),
			RevisionScope:     string(spec.RevisionScope),
			UnwatchableReason: string(spec.NonWatchableReason),
			SupportsSinceOpen: spec.SupportsSinceOpen,
			HasClockInput:     hasClock,
		})
		for _, k := range spec.Keys {
			keyRows = append(keyRows, WatchKeyRow{
				Relation:   spec.Name,
				Columns:    slices.Clone(k.Columns),
				Stability:  string(k.Stability),
				Disclosure: string(k.Disclosure),
			})
		}
	}
	reasons := sqlshape.RefusalReasons()
	refusals := make([]WatchRefusalRow, len(reasons))
	for i, reason := range reasons {
		refusals[i] = WatchRefusalRow{Reason: string(reason)}
	}
	return relRows, keyRows, refusals
}
