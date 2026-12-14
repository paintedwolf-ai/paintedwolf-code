package vocabsets

import (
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
			r.Report("%s %s: expected one %s, got %d", key.file, key.binding, key.shape, len(matches))
			return nil
		}
		return &sets[matches[0]]
	}
	link := func(source collectionRole, consumers ...collectionRole) {
		decl := one(source)
		for _, consumer := range consumers {
			use := one(consumer)
			if use == nil || decl == nil {
				continue
			}
			if !slices.Equal(use.Members, decl.Members) {
				r.Diff(consumer.file+" "+consumer.binding+" against "+source.file+" "+source.binding, decl.Members, use.Members)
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
	link(property("operation-schemas/jq", "format"),
		property("operation-schemas/jq_edit", "format"),
		goTable("tools/native/jq/decode", "parseFormat", "slice"))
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
}
