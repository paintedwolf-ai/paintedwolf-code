package enumclosure

import (
	"go/ast"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const sourcefeedDir = "internal/sourcefeed"

type emitSite struct{ dir, function, call string }

var userMutationSites = []emitSite{
	{"internal/projectsource", "commitSourceMutationTxWithCache", "EmitBatchTx"},
	{"internal/projectsource", "sourceSettlement.commitWithoutStore", "EmitBatch"},
}

var emitterSites = map[sourcefeed.EmitDoor][]emitSite{
	sourcefeed.DoorAgentMutation: {
		{"internal/tools/native", "commitAgentMutationTx", "EmitTx"},
		{"internal/tools/native", "commitAgentMutationWithoutStore", "Emit"},
	},
	sourcefeed.DoorEditorSave:      {{"internal/editordoc", "saveCommitter.commit", "EmitTx"}},
	sourcefeed.DoorWorkerPromotion: {{"internal/worker", "SQLStore.CommitPromotion", "EmitBatchTx"}},
	sourcefeed.DoorUserPut:         userMutationSites,
	sourcefeed.DoorUserPost:        userMutationSites,
	sourcefeed.DoorRename:          userMutationSites,
	sourcefeed.DoorDelete:          userMutationSites,
	sourcefeed.DoorCopy:            userMutationSites,
	sourcefeed.DoorReplaceApply:    userMutationSites,
}

var emitDoorRule = invariants.Invariant{
	Name:    "source-feed-doors-have-emit-sites",
	Claim:   "Source feed doors have emit sites.",
	Anchors: emitDoorAnchors(),
	Check:   checkEmitDoors,
}

func emitDoorAnchors() []invariants.Anchor {
	anchors := []invariants.Anchor{invariants.Decl(sourcefeedDir, "EmitDoor")}
	seen := map[emitSite]bool{}
	for _, door := range sortedKeys(emitterSites) {
		for _, site := range emitterSites[door] {
			if !seen[site] {
				anchors = append(anchors, invariants.Func(site.dir, site.function))
				seen[site] = true
			}
		}
	}
	return anchors
}

func checkEmitDoors(r *invariants.Run) {
	declared := stringEnumValues(r, sourcefeedDir, "EmitDoor")
	feedPkg := r.TypedPackage(sourcefeedDir).Types.Path()
	seen := map[emitSite]bool{}
	var registered []string
	for _, door := range sortedKeys(emitterSites) {
		registered = append(registered, string(door))
		sites := emitterSites[door]
		r.Expect(len(sites), "emit sites for "+string(door))
		for _, site := range sites {
			decl := r.Declaration(site.dir, site.function)
			fn := decl.Node.(*ast.FuncDecl)
			found, checked := seen[site]
			if !checked {
				target := invariants.Identity{Pkg: feedPkg, Name: site.call}
				r.RefsTo(decl.File, fn.Body, func(ref invariants.Reference) {
					if ref.Use == invariants.RefCall {
						found = true
					}
				}, target)
				seen[site] = found
			}
			if !found {
				r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(fn.Pos())}, "%s (%s) must call sourcefeed.%s", site.function, door, site.call)
			}
		}
	}
	for value, name := range declared {
		family, operation, ok := strings.Cut(value, ".")
		if !ok || family == "" || operation == "" {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s = %q must contain a door family and operation", name, value)
		}
	}
	var declaredItems, registeredItems []invariants.Item
	for _, k := range sortedKeys(declared) {
		declaredItems = append(declaredItems, invariants.InputItem(invariants.InputSite{File: "lycaon/" + sourcefeedDir, Key: k}))
	}
	for _, k := range registered {
		registeredItems = append(registeredItems, invariants.InputItem(invariants.InputSite{File: "lycaon/test/contract/invariants/enumclosure/sourcefeed.go", Key: k}))
	}
	r.ExactCoverage("emit_doors",
		invariants.Side{Name: "declared source-feed doors", Items: declaredItems},
		invariants.Side{Name: "registered emit sites", Items: registeredItems},
	)
}
