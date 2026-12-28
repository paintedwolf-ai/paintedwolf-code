package vocabsets

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

type collectionRole struct {
	file, binding, shape string
}

// Verify projections by both ends of the relationship. A deleted, empty,
// ambiguous or diverging table fails even if it stops being a duplicate.
// Keep the declaration in the duplicate search for additional consumers.
func verifySchemaConsumers(r *invariants.Run, sets []LiteralSet) {
	index := map[collectionRole][]int{}
	for i, s := range sets {
		key := collectionRole{s.File, s.Location, s.Shape}
		index[key] = append(index[key], i)
	}
	one := func(key collectionRole) *LiteralSet {
		matches := index[key]
		if len(matches) != 1 {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s %s: expected one %s, got %d", key.file, key.binding, key.shape, len(matches))
			return nil
		}
		return &sets[matches[0]]
	}
	diffIdx := 0
	link := func(source collectionRole, consumers ...collectionRole) {
		decl := one(source)
		for _, consumer := range consumers {
			use := one(consumer)
			if use == nil || decl == nil {
				continue
			}
			if !slices.Equal(use.Members, decl.Members) {
				diffIdx++
				declItems := make([]invariants.Item, 0, len(decl.Members))
				for _, m := range decl.Members {
					declItems = append(declItems, invariants.InputItem(invariants.InputSite{File: source.file, Key: m}))
				}
				useItems := make([]invariants.Item, 0, len(use.Members))
				for _, m := range use.Members {
					useItems = append(useItems, invariants.InputItem(invariants.InputSite{File: consumer.file, Key: m}))
				}
				r.EquivalentSets(fmt.Sprintf("schema_consumer_%d", diffIdx),
					invariants.Side{Name: source.file + " " + source.binding, Items: declItems},
					invariants.Side{Name: consumer.file + " " + consumer.binding, Items: useItems},
				)
				continue
			}
			use.NonSet = "verified projection of " + source.file + " " + source.binding
		}
	}
	property := func(schema, property string) collectionRole {
		return collectionRole{platformTools + schema + ".yaml", "/schema/properties/" + property + "/enum", "sequence"}
	}
	goTable := func(file, binding, shape string) collectionRole {
		return collectionRole{"lycaon/internal/" + file + ".go", binding, shape}
	}
	// These are projection identities. Runtime contracts still check the
	// actual values, including mapped versus unsupported OAR anchors.
	core := one(goTable("oarcore/vocab", "=coreAnchors", "slice"))
	adapters := one(goTable("oar/host", "=hostCoreAdapters", "map"))
	if core != nil && adapters != nil {
		for _, key := range adapters.Members {
			if !slices.Contains(core.Members, key) {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "host adapter for undeclared core anchor %q", key)
			}
		}
		adapters.NonSet = "core anchor adapters checked by TestHostCapabilityDocumentCoversEveryCoreAnchor"
	}
	link(goTable("oarcore/vocab", "=profiles", "map"),
		collectionRole{stockPacks + "platform/host/anchors/oar-profile.yaml", "/profiles", "sequence"})
	link(goTable("coordinator/surface/fact_registry", "=factKinds", "map"),
		goTable("coordinator/surface/facts", "SurfaceFacts.AsMap", "map"))
	link(goTable("theme/iconography", "=iconElements", "map"),
		goTable("theme/svg_geometry", "=iconAttrsByElement", "map"))
	link(goTable("hostos/conventions", "=conventions", "map"),
		goTable("contribution/vocabulary", "=osInterceptedChords", "map"))
	link(collectionRole{stockPacks + "platform/host/user-notices/root_busy.yaml", "/context_schema/optional", "sequence"},
		goTable("session/projectcontrol/root_dependents", "RootDependents.Details", "map"))
	link(property("operation-schemas/jq", "format"),
		property("operation-schemas/jq_edit", "format"),
		goTable("tools/native/jq/decode", "=documentFormats", "map"))
	link(property("operation-schemas/git_merge", "mode"),
		goTable("git/operation_plan", "*operationPlan.merge=flags", "map"))
	link(property("schemas/render_view", "theme"),
		goTable("browser/designkit/viewport", "=themes", "slice"))
	link(property("schemas/ask_user", "purpose"),
		goTable("workflow/inputs/asks", "=askUserPurposes", "slice"),
		collectionRole{stockPacks + "hitl/policy/ASK_USER_PURPOSE_INVALID.yaml", "/x-paintedwolf-scenarios/0/vars/ask_purposes", "sequence"})
	link(property("schemas/update_progress", "objective/properties/artifact/properties/kind"),
		goTable("progress/verification", "=verificationArtifactKinds", "slice"))
	link(property("schemas/update_progress", "objective/properties/predicate/properties/kind"),
		goTable("progress/verification", "=verificationPredicates", "map"))
	link(collectionRole{platformTools + "schemas/view_video.yaml", "/schema/properties/crop/required", "sequence"},
		goTable("browser/video_decode", "*Pool.DecodeVideo=crop", "map"))
	link(collectionRole{platformTools + "schemas/watch.yaml", "/schema/properties/conditions/items/properties/calendar/properties/days/items/enum", "sequence"},
		collectionRole{"lycaon-den/src/watches/watch-format.ts", "DAY_LABELS", "typed-record"})
	link(collectionRole{"lycaon/config/runtime/ocrengine/pin.yaml", "/recognition_languages", "sequence"},
		collectionRole{"scripts/linux_release/installed_cases/document_suite/rasters/generate.py", "=LANGUAGES/dictionary", "dict"})
}
