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
	// to the relations written when a delivery runs, for static feedback refusal.
	DeliveryEffects map[string][]string
	// KnownIDResolver resolves an id = ? bound parameter on a question relation
	// to its kind (returns "", false if the ID does not exist -> target_unbound).
	KnownIDResolver func(relation string, id sqlshape.ParamValue) (kind string, exists bool)
	// Reachable filters whether a relation is reachable in the recipient's view.
	// Nil means all catalog relations are reachable.
	Reachable func(rel recordrelations.Relation) bool
}

// RecordRelationsCatalog adapts recordrelations into sqlshape.CatalogView
// without duplicating SD22's relation readers.
type RecordRelationsCatalog struct {
	byName          map[string]sqlshape.RelationSpec
	deliveryEffects map[string][]string
	knownIDResolver func(relation string, id sqlshape.ParamValue) (string, bool)
}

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
	effects := map[string][]string{}
	for dest, list := range opts.DeliveryEffects {
		effects[dest] = slices.Clone(list)
	}
	return &RecordRelationsCatalog{
		byName:          byName,
		deliveryEffects: effects,
		knownIDResolver: opts.KnownIDResolver,
	}
}

func (c *RecordRelationsCatalog) LookupRelation(_, name string) (sqlshape.RelationSpec, bool) {
	spec, ok := c.byName[strings.ToLower(name)]
	return spec, ok
}

func (c *RecordRelationsCatalog) LookupDeliveryEffects(destination string, _ string) []string {
	return c.deliveryEffects[destination]
}

func (c *RecordRelationsCatalog) ResolveBoundID(relation string, id sqlshape.ParamValue) (string, bool) {
	if c.knownIDResolver == nil {
		return "", false
	}
	return c.knownIDResolver(relation, id)
}

func relationToSpec(r recordrelations.Relation) sqlshape.RelationSpec {
	name := string(r.Name)
	spec := sqlshape.RelationSpec{
		Name:        name,
		Columns:     slices.Clone(r.Columns),
		Persistable: r.Persistable,
	}
	if r.Watch == nil {
		// Unmarked catalog relations are not watchable; classify known never-watchable
		// families with their SD21 §2 catalog reasons.
		spec.Watchable = false
		spec.UnwatchableReason = defaultUnwatchableReason(r)
		return spec
	}
	w := r.Watch
	if w.UnwatchableReason != "" {
		spec.Watchable = false
		spec.UnwatchableReason = string(w.UnwatchableReason)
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
	spec.SnapshotScopedCols = slices.Clone(w.SnapshotScoped)

	for _, inp := range w.RevisionInputs {
		spec.RevisionInputs = append(spec.RevisionInputs, sqlshape.RevisionInput{
			Store:       inp.Store,
			Table:       inp.Table,
			Contract:    sqlshape.InputContract(inp.Contract),
			ClockColumn: inp.ClockColumn,
			ClockKind:   sqlshape.ClockKind(inp.ClockKind),
			Generated:   inp.Generated,
		})
	}
	for _, k := range w.Keys {
		spec.UniqueKeys = append(spec.UniqueKeys, sqlshape.UniqueKeySpec{
			Columns:    slices.Clone(k.Columns),
			Stability:  sqlshape.KeyStability(k.Stability),
			Disclosure: sqlshape.KeyDisclosure(k.Disclosure),
		})
	}
	if len(w.Kinds) > 0 {
		spec.RequiresKindFilter = true
		spec.Kinds = make(map[string]sqlshape.KindSpec, len(w.Kinds))
		for _, ke := range w.Kinds {
			var inputs []sqlshape.RevisionInput
			for _, inp := range ke.RevisionInputs {
				inputs = append(inputs, sqlshape.RevisionInput{
					Store:       inp.Store,
					Table:       inp.Table,
					Contract:    sqlshape.InputContract(inp.Contract),
					ClockColumn: inp.ClockColumn,
					ClockKind:   sqlshape.ClockKind(inp.ClockKind),
					Generated:   inp.Generated,
				})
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

func defaultUnwatchableReason(r recordrelations.Relation) string {
	switch string(r.Name) {
	case "messages", "message_parts", "held_calls", "observations", "diagnostics",
		"watches", "watch_alternatives", "watch_history", "watch_condition_text":
		return string(recordrelations.UnwatchableFeedsDelivery)
	case "scan_accounting":
		return string(recordrelations.UnwatchableHostOperation)
	case "git_commits", "git_commit_files", "verification_inputs", "method_choices":
		return string(recordrelations.UnwatchableHistory)
	}
	if r.Completeness == recordrelations.GitHistory {
		return string(recordrelations.UnwatchableHistory)
	}
	return "not_watchable"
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
		hasClock := false
		for _, inp := range spec.RevisionInputs {
			if inp.Contract == sqlshape.ContractClock {
				hasClock = true
				break
			}
		}
		relRows = append(relRows, WatchRelationRow{
			Relation:          spec.Name,
			Watchable:         spec.Watchable,
			Kind:              string(spec.Kind),
			RevisionScope:     string(spec.RevisionScope),
			UnwatchableReason: spec.UnwatchableReason,
			SupportsSinceOpen: spec.SupportsSinceOpen,
			HasClockInput:     hasClock,
		})
		for _, k := range spec.UniqueKeys {
			keyRows = append(keyRows, WatchKeyRow{
				Relation:   spec.Name,
				Columns:    slices.Clone(k.Columns),
				Stability:  string(k.Stability),
				Disclosure: string(k.Disclosure),
			})
		}
	}
	refusals := []WatchRefusalRow{
		{Reason: string(sqlshape.RefusalInvalidSQL)},
		{Reason: string(sqlshape.RefusalParameters)},
		{Reason: string(sqlshape.RefusalRelationNotWatchable)},
		{Reason: string(sqlshape.RefusalRelationRemoved)},
		{Reason: string(sqlshape.RefusalFeedsOwnDelivery)},
		{Reason: string(sqlshape.RefusalClockDependent)},
		{Reason: string(sqlshape.RefusalNonDeterministic)},
		{Reason: string(sqlshape.RefusalTargetUnbound)},
		{Reason: string(sqlshape.RefusalKindRequired)},
		{Reason: string(sqlshape.RefusalColumnNotApplicable)},
		{Reason: string(sqlshape.RefusalOccurrenceShape)},
		{Reason: string(sqlshape.RefusalKeyRequired)},
		{Reason: string(sqlshape.RefusalKeyNotUnique)},
		{Reason: string(sqlshape.RefusalKeyNotProjected)},
		{Reason: string(sqlshape.RefusalSnapshotScopedID)},
		{Reason: string(sqlshape.RefusalScopeNotStanding)},
		{Reason: string(sqlshape.RefusalCrossDatabase)},
		{Reason: string(sqlshape.RefusalBudget)},
	}
	return relRows, keyRows, refusals
}
