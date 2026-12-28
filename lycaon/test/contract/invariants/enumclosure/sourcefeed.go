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
		{"internal/projectsource", "sourceSettlement.commitPreparedRows", "EmitBatchTx"},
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

// hasDirectCall reports whether body calls target directly or inside a callback
// function literal passed to a call expression (such as store.Tx(ctx, func...)).
// Uninvoked nested function literals (e.g. _ = func() { ... }) are ignored.
// Note: snib/arch.RequireCalls cannot be used directly here because it rejects
// both store.Tx callback literals and unexamined platform files under the
// current single-context invariants.Layout.
func hasDirectCall(r *invariants.Run, file *invariants.GoFile, body *ast.BlockStmt, target invariants.Identity) bool {
	if body == nil {
		return false
	}
	callbackLits := map[*ast.FuncLit]bool{}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		if fl, ok := n.(*ast.FuncLit); ok {
			return callbackLits[fl]
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if res := r.ResolveCall(file, call); res.IsResolved() && res.Object == target {
			found = true
			return false
		}
		if fl, ok := ast.Unparen(call.Fun).(*ast.FuncLit); ok {
			callbackLits[fl] = true
		}
		for _, arg := range call.Args {
			if fl, ok := ast.Unparen(arg).(*ast.FuncLit); ok {
				callbackLits[fl] = true
			}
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
				found = hasDirectCall(r, decl.File, fn.Body, target)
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
