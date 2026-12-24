package queryengine

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
)

// CatalogAdapterOptions configures how RecordRelationsCatalog projects the
// compiled recordrelations catalog into sqlshape.CatalogView.
type CatalogAdapterOptions struct {
	// Relations overrides recordrelations.All() when non-nil (useful for tests
	// or custom catalog snapshots).
	Relations []recordrelations.Relation
	// Kinds adds the kinds of a relation whose vocabulary another module owns.
	Kinds map[recordrelations.Name][]sqlshape.KindSpec
	// TargetChecker validates a bound target for relations requiring named targets.
	TargetChecker func(relation string, target sqlshape.ParamValue) sqlshape.TargetCheckResult
}

// RecordRelationsCatalog adapts recordrelations into sqlshape.CatalogView
// without duplicating SD22's relation readers.
type RecordRelationsCatalog struct {
	byName          map[string]sqlshape.RelationSpec
	deliveryEffects []sqlshape.DeliveryEffect
	targetChecker   func(relation string, target sqlshape.ParamValue) sqlshape.TargetCheckResult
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
	byName := make(map[string]sqlshape.RelationSpec, len(rels))
	var effects []sqlshape.DeliveryEffect
	for _, r := range rels {
		spec := relationToSpec(r)
		for _, kind := range opts.Kinds[r.Name] {
			if spec.Kinds == nil {
				spec.QuestionRelation, spec.Kinds = true, map[string]sqlshape.KindSpec{}
			}
			spec.Kinds[kind.Kind] = kind
		}
		byName[strings.ToLower(string(r.Name))] = spec
		if spec.NonWatchableReason == sqlshape.NonWatchableFeedsDelivery {
			effects = append(effects, sqlshape.DeliveryEffect{Relation: string(r.Name)})
		}
	}
	return &RecordRelationsCatalog{
		byName:          byName,
		deliveryEffects: effects,
		targetChecker:   opts.TargetChecker,
	}
}

func (c *RecordRelationsCatalog) LookupRelation(_, name string) (sqlshape.RelationSpec, bool) {
	spec, ok := c.byName[strings.ToLower(name)]
	return spec, ok
}

func (c *RecordRelationsCatalog) CheckTarget(relation string, target sqlshape.ParamValue) sqlshape.TargetCheckResult {
	if c.targetChecker == nil {
		return sqlshape.TargetCheckResult{Permitted: true}
	}
	return c.targetChecker(relation, target)
}

// DeliveryEffects returns what every delivery writes, whatever its destination.
func (c *RecordRelationsCatalog) DeliveryEffects(string) []sqlshape.DeliveryEffect {
	return c.deliveryEffects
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
	if open := w.SinceOpen; open != nil {
		spec.SinceOpen = &sqlshape.SinceOpenSpec{EventKind: open.EventValue, StateKey: open.StateKey, StateRelation: string(open.StateRelation), OpenState: open.OpenState}
	}
	spec.CoalesceNewest = w.Coalesce == "newest"
	spec.SnapshotScoped = slices.Clone(w.SnapshotScoped)

	for _, inp := range w.RevisionInputs {
		spec.RevisionInputs = append(spec.RevisionInputs, revisionInput(inp))
		if inp.Generated {
			spec.Generated = true
		}
		if inp.Contract == recordrelations.WatchContractClock && inp.ClockColumn != "" {
			spec.ClockColumns = append(spec.ClockColumns, sqlshape.ClockColumnSpec{Column: inp.ClockColumn})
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
	if r.Completeness == recordrelations.GitHistory {
		return sqlshape.NonWatchableHistory
	}
	return sqlshape.NonWatchableUndeclared
}
