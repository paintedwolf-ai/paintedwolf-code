package enumclosure

import (
	"go/ast"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const sourcefeedDir = "internal/sourcefeed"

type emitSite struct {
	dir, function, call string
	directOnly          bool
}

var userMutationSites = []emitSite{
	{dir: "internal/projectsource", function: "commitSourceMutationTxWithCache", call: "EmitBatchTx"},
	{dir: "internal/projectsource", function: "sourceSettlement.commitWithoutStore", call: "EmitBatch"},
}

var emitterSites = map[sourcefeed.EmitDoor][]emitSite{
	sourcefeed.DoorAgentMutation: {
		{dir: "internal/tools/native", function: "commitAgentMutationTx", call: "EmitTx"},
		{dir: "internal/tools/native", function: "commitAgentMutationWithoutStore", call: "Emit"},
		{dir: "internal/projectsource", function: "sourceSettlement.commitPreparedRows", call: "EmitBatchTx", directOnly: true},
	},
	sourcefeed.DoorEditorSave:      {{dir: "internal/editordoc", function: "saveCommitter.commit", call: "EmitTx"}},
	sourcefeed.DoorWorkerPromotion: {{dir: "internal/worker", function: "SQLStore.CommitPromotion", call: "EmitBatchTx"}},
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

// hasStrictDirectCall reports whether body directly invokes target synchronously
// outside any nested function literal, defer statement, or go statement.
// Note: snib/arch.RequireCalls cannot be used directly here yet because it
// enforces Layout.Unexamined across internal/projectsource platform files
// under the current single-context invariants.Layout.
func hasStrictDirectCall(r *invariants.Run, file *invariants.GoFile, body *ast.BlockStmt, target invariants.Identity) bool {
	if body == nil {
		return false
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		switch n.(type) {
		case *ast.FuncLit, *ast.DeferStmt, *ast.GoStmt:
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if res := r.ResolveCall(file, call); res.IsResolved() && res.Object == target {
			found = true
			return false
		}
		return true
	})
	return found
}

func checkEmitDoors(r *invariants.Run) {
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
				if site.directOnly {
					found = hasStrictDirectCall(r, decl.File, fn.Body, target)
				} else {
					r.RefsTo(decl.File, fn.Body, func(ref invariants.Reference) {
						if ref.Use == invariants.RefCall {
							found = true
						}
					}, target)
				}
				seen[site] = found
			}
			if !found {
				r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(fn.Pos())}, "%s (%s) must call sourcefeed.%s", site.function, door, site.call)
			}
		}
	}

	declaredItems := r.StringConstants(sourcefeedDir, "EmitDoor", invariants.Value)
	r.Expect(len(declaredItems), "declared source-feed doors")
	for _, item := range declaredItems {
		key := item.Key()
		family, operation, ok := strings.Cut(key, ".")
		if !ok || family == "" || operation == "" {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "source-feed door %q must contain a door family and operation", key)
		}
	}
	var registeredItems []invariants.Item
	for _, k := range registered {
		registeredItems = append(registeredItems, invariants.InputItem(invariants.InputSite{File: "lycaon/test/contract/invariants/enumclosure/sourcefeed.go", Key: k}))
	}
	r.ExactCoverage("emit_doors",
		invariants.Side{Name: "declared source-feed doors", Items: declaredItems},
		invariants.Side{Name: "registered emit sites", Items: registeredItems},
	)
}
