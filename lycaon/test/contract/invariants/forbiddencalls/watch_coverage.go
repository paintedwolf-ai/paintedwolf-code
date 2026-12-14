package forbiddencalls

import (
	"fmt"
	"go/ast"
	"go/token"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var watchCoverage = []invariants.Invariant{{
	// A truncated watch stops the epoch moving without reporting it, so epoch
	// equality is trusted only after consulting repochange.Coverage or
	// DirWatched at the grain of the claim.
	Name:    "epoch-fast-paths-consult-watch-coverage",
	Anchors: []invariants.Anchor{invariants.Func("internal/repochange", "EpochCurrent")},
	Exempt:  epochTrustExemptions,
	Check: func(r *invariants.Run) {
		repochangePkg := r.Go().Pkg("internal/repochange")
		var funcs []*epochFunc
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config") {
			if isDoorTestSupport(f) {
				continue
			}
			f.Funcs(func(fn *ast.FuncDecl) { funcs = append(funcs, inspectEpochFunc(f, repochangePkg, fn)) })
		}
		consults := coverageConsultingFuncs(funcs)
		for _, fn := range funcs {
			if fn.comparesEpochs && !r.Exempt(fn.key) && !consults[fn] {
				r.Report("%s trusts epoch equality without repochange.Coverage or DirWatched", fn.key)
			}
		}
	},
}}

type epochCall struct {
	name     string // called function or method name
	pkgPath  string // resolved import path for package-qualified calls, "" otherwise
	isMethod bool   // true for selector calls whose receiver is not an imported package
}

type epochFunc struct {
	key            string // repo-relative file:FuncName
	name           string // function name alone, for call resolution
	pkg            string // repo-relative package directory
	pkgPath        string // full import path of declaring package
	file           *invariants.GoFile
	isMethod       bool
	comparesEpochs bool
	consults       bool
	calls          []epochCall
}

func inspectEpochFunc(f *invariants.GoFile, repochangePkg string, fn *ast.FuncDecl) *epochFunc {
	info := &epochFunc{
		key:      fmt.Sprintf("%s:%s", f.Rel, fn.Name.Name),
		name:     fn.Name.Name,
		pkg:      f.Dir,
		pkgPath:  f.Pkg,
		file:     f,
		isMethod: fn.Recv != nil && len(fn.Recv.List) > 0,
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if (node.Op == token.EQL || node.Op == token.NEQ) &&
				!isConstantEpochOperand(node.X) && !isConstantEpochOperand(node.Y) &&
				(namesEpoch(node.X) || namesEpoch(node.Y)) {
				info.comparesEpochs = true
			}
		case *ast.CallExpr:
			if pkgPath, selName, ok := f.Qualified(node.Fun); ok {
				switch {
				case pkgPath == repochangePkg && selName == "EpochCurrent":
					info.comparesEpochs = true
				case pkgPath == repochangePkg && (selName == "Coverage" || selName == "DirWatched"):
					info.consults = true
				case selName != "":
					info.calls = append(info.calls, epochCall{name: selName, pkgPath: pkgPath})
				}
				return true
			}
			name, pkg := epochCallName(node)
			switch {
			case pkg == "repochange" && name == "EpochCurrent":
				info.comparesEpochs = true
			case pkg == "repochange" && (name == "Coverage" || name == "DirWatched"):
				info.consults = true
			case name != "":
				_, isSel := node.Fun.(*ast.SelectorExpr)
				info.calls = append(info.calls, epochCall{name: name, isMethod: isSel})
			}
		}
		return true
	})
	return info
}

// coverageConsultingFuncs follows same-package calls, import-resolved package
// calls, and unambiguous method calls into packages imported by the caller file.
func coverageConsultingFuncs(funcs []*epochFunc) map[*epochFunc]bool {
	byPkgFunc := map[string][]*epochFunc{}
	byPkgMethod := map[string][]*epochFunc{}
	methodsByName := map[string][]*epochFunc{}
	for _, fn := range funcs {
		if fn.isMethod {
			byPkgMethod[fn.pkgPath+"."+fn.name] = append(byPkgMethod[fn.pkgPath+"."+fn.name], fn)
			methodsByName[fn.name] = append(methodsByName[fn.name], fn)
		} else {
			byPkgFunc[fn.pkgPath+"."+fn.name] = append(byPkgFunc[fn.pkgPath+"."+fn.name], fn)
		}
	}
	resolve := func(from *epochFunc, call epochCall) []*epochFunc {
		if call.pkgPath != "" {
			return byPkgFunc[call.pkgPath+"."+call.name]
		}
		if !call.isMethod {
			if targets := byPkgFunc[from.pkgPath+"."+call.name]; len(targets) > 0 {
				return targets
			}
			return nil
		}
		if targets := byPkgMethod[from.pkgPath+"."+call.name]; len(targets) > 0 {
			return targets
		}
		var imported []*epochFunc
		for _, cand := range methodsByName[call.name] {
			if from.file.Imports(cand.pkgPath) {
				imported = append(imported, cand)
			}
		}
		if len(imported) == 1 {
			return imported
		}
		return nil
	}
	consults := map[*epochFunc]bool{}
	for _, fn := range funcs {
		if fn.consults {
			consults[fn] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for _, fn := range funcs {
			if consults[fn] {
				continue
			}
			for _, call := range fn.calls {
				for _, target := range resolve(fn, call) {
					if consults[target] {
						consults[fn] = true
						changed = true
						break
					}
				}
				if consults[fn] {
					break
				}
			}
		}
	}
	return consults
}

func epochCallName(call *ast.CallExpr) (name, pkg string) {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name, ""
	case *ast.SelectorExpr:
		if id, ok := fun.X.(*ast.Ident); ok {
			return fun.Sel.Name, id.Name
		}
		return fun.Sel.Name, ""
	}
	return "", ""
}

// Presence checks do not compare observation generations. In particular, a
// parsed Unix timestamp pointer being non-nil says nothing about watch freshness.
func isConstantEpochOperand(expr ast.Expr) bool {
	expr = ast.Unparen(expr)
	if _, ok := expr.(*ast.BasicLit); ok {
		return true
	}
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == "nil"
}

// namesEpoch ignores package qualifiers when identifying epoch operands.
func namesEpoch(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			if strings.Contains(strings.ToLower(node.Sel.Name), "epoch") {
				found = true
				return false
			}
			if _, isPkg := node.X.(*ast.Ident); isPkg {
				return false
			}
		case *ast.Ident:
			if strings.Contains(strings.ToLower(node.Name), "epoch") {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

// epochTrustExemptions compare epochs that are not watch-observation freshness.
var epochTrustExemptions = []invariants.Exemption{
	{Key: "internal/app/sessions/credential_index.go:current", Reason: "consults repochange.Coverage through the index's injected coverage func"},
	{Key: "internal/app/sessions/credential_index.go:next", Reason: "consults repochange.Coverage through the index's injected coverage func"},
	{Key: "internal/briefingstore/store.go:checkEpoch", Reason: "compares SQLite briefing cache_epoch invalidation counter, not filesystem watch state"},
	{Key: "internal/briefingstore/targets.go:Resolve", Reason: "compares SQLite briefing cache_epoch invalidation counter, not filesystem watch state"},
	{Key: "internal/browser/timeline_record.go:sampleRegions", Reason: "compares in-page DOM geometry counter, not filesystem watch state"},
	{Key: "internal/editordoc/agent_presence.go:anchorSpans", Reason: "compares CRDT document replica identity epoch, not filesystem watch state"},
	{Key: "internal/editordoc/replica_commit.go:SubmitReplica", Reason: "compares CRDT replica identity epoch, not filesystem watch state"},
	{Key: "internal/editordoc/replica_commit.go:acceptReplica", Reason: "compares CRDT replica identity epoch, not filesystem watch state"},
	{Key: "internal/editordoc/service.go:projectionVector", Reason: "compares retained CRDT replica identity to select a differential update; source freshness is established by the observed document open"},
	{Key: "internal/editordoc/rewind_semantic.go:semanticRewindUndos", Reason: "compares retained CRDT identity epochs"},
	{Key: "internal/sourceledger/comparison_authorship.go:attachComparisonAttribution", Reason: "compares CRDT identity epochs on immutable retained versions, not filesystem observation freshness"},
	{Key: "internal/sourceledger/publication_authorship.go:recordPublicationAuthorship", Reason: "compares CRDT identity epochs on retained document versions, not filesystem observation freshness"},
	{Key: "internal/sourceledger/recorded_text_authors.go:recordedTextAuthors", Reason: "compares CRDT identity epochs on immutable retained versions, not filesystem observation freshness"},
	{Key: "internal/sourceledger/recorded_text_edits.go:recordedTextEdits", Reason: "compares CRDT identity epochs on immutable retained versions, not filesystem observation freshness"},
	{Key: "internal/repochange/debounce.go:NotifyWorktreeChanges", Reason: "records gaps in a notification batch; cache consumers separately verify observation coverage"},
	{Key: "internal/repochange/epoch_continuity.go:ContiguousAfter", Reason: "checks event stream continuity; consumers separately verify observation coverage"},
	{Key: "internal/repochange/notify.go:EpochCurrent", Reason: "the primitive itself; coverage is a separate question its callers ask"},
	{Key: "internal/repochange/publication.go:PublicationAfter", Reason: "looks up an in-flight notification in the current process; cache consumers separately verify observation coverage"},
	{Key: "internal/sourcecatalog/refresh.go:buildRoot", Reason: "the comparison rejects a catalog build whose tree moved under it; it reuses nothing, and any consumer of the stamped generation is the one that must trust it"},
	{Key: "internal/sourcecatalog/directory_collection.go:collectDirectoryObservation", Reason: "reuses a listing only when the directory's fresh stat stamp also matches, which holds whether or not a watch covered the directory"},
	{Key: "internal/sourcecatalog/store_core.go:settleEpoch", Reason: "records the epoch a completed pass observed and queues known concurrent changes; openStore owns reuse and consults coverage with a bounded validation age"},
	{Key: "internal/sourceledger/inventory.go:InventoryState", Reason: "reports whether the completed inventory matches the requested one; the decision to refresh belongs to EnsureInventory, which consults coverage"},
}
