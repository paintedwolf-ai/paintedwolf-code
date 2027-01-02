// Package catalogload holds the cross-reference invariants of the stock catalog:
// packs, agents, tools, workflows, guidance and notices, read through their
// production loaders.
package catalogload

import (
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Family is the catalog-load rule table.
var Family = invariants.Family{Name: "catalog-load", Invariants: slices.Concat(
	guidanceCodes,
	toolCatalog,
	configYAML,
	bindingClosure,
	policyCopy,
	topology,
	workflows,
	phaseGraph,
	rulesConfig,
	toolConditions,
	planRejections,
	noticeClosure,
	surfaces,
	providers,
	scanning,
	detectionPacks,
	sessionCatalog,
	toolSchemaArgs,
	rejectTemplates,
	shownRows,
)}
