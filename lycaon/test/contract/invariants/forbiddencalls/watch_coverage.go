package forbiddencalls

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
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
		prog := r.Types()
		typedByRel := map[string]*invariants.TypedPackage{}
		typedSyntaxByRel := map[string]*ast.File{}
		for _, pkg := range prog.Packages {
			for i, f := range pkg.Files {
				typedByRel[f.Rel] = pkg
				if i < len(pkg.Syntax()) {
					typedSyntaxByRel[f.Rel] = pkg.Syntax()[i]
				}
			}
		}
		var funcs []*epochFunc
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config") {
			if isDoorTestSupport(f) {
				continue
			}
			if pkg, ok := typedByRel[f.Rel]; ok {
				if syntax := typedSyntaxByRel[f.Rel]; syntax != nil {
					for _, decl := range syntax.Decls {
						if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
							funcs = append(funcs, inspectTypedEpochFunc(f, pkg.Info, repochangePkg, fn))
						}
					}
					continue
				}
			}
			f.Funcs(func(fn *ast.FuncDecl) { funcs = append(funcs, inspectFallbackEpochFunc(f, repochangePkg, fn)) })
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
	obj          *types.Func // exact type-checked callee when available
	name         string      // fallback callee name for non-host build-tagged files
	pkgPath      string      // fallback resolved package path
	selfReceiver string      // fallback receiver type name when calling through the enclosing method's own receiver ident
}

type epochFunc struct {
	key            string // repo-relative file:FuncName
	name           string // function name alone
	pkgPath        string // full import path of declaring package
	recvType       string // receiver type name for methods, "" for functions
	obj            *types.Func
	comparesEpochs bool
	consults       bool
	calls          []epochCall
}

func inspectTypedEpochFunc(f *invariants.GoFile, info *types.Info, repochangePkg string, fn *ast.FuncDecl) *epochFunc {
	obj, _ := info.Defs[fn.Name].(*types.Func)
	out := &epochFunc{
		key:      fmt.Sprintf("%s:%s", f.Rel, fn.Name.Name),
		name:     fn.Name.Name,
		pkgPath:  f.Pkg,
		recvType: invariants.ReceiverType(fn),
		obj:      obj,
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if (node.Op == token.EQL || node.Op == token.NEQ) &&
				!isConstantEpochOperand(node.X) && !isConstantEpochOperand(node.Y) &&
				(namesEpoch(node.X) || namesEpoch(node.Y)) {
				out.comparesEpochs = true
			}
		case *ast.CallExpr:
			callee := resolveTypedCallee(info, node.Fun)
			if callee == nil {
				return true
			}
			if callee.Pkg() != nil && callee.Pkg().Path() == repochangePkg {
				switch callee.Name() {
				case "EpochCurrent":
					out.comparesEpochs = true
					return true
				case "Coverage", "DirWatched":
					out.consults = true
					return true
				}
			}
			out.calls = append(out.calls, epochCall{obj: callee})
		}
		return true
	})
	return out
}

func resolveTypedCallee(info *types.Info, fun ast.Expr) *types.Func {
	switch expr := ast.Unparen(fun).(type) {
	case *ast.Ident:
		fn, _ := info.Uses[expr].(*types.Func)
		return fn
	case *ast.SelectorExpr:
		if sel := info.Selections[expr]; sel != nil {
			fn, _ := sel.Obj().(*types.Func)
			return fn
		}
		fn, _ := info.Uses[expr.Sel].(*types.Func)
		return fn
	}
	return nil
}

// inspectFallbackEpochFunc handles files excluded by host build constraints.
// It resolves only direct package-qualified calls, same-package functions, and
// calls through the enclosing method's own receiver identifier.
func inspectFallbackEpochFunc(f *invariants.GoFile, repochangePkg string, fn *ast.FuncDecl) *epochFunc {
	recvIdent := ""
	if fn.Recv != nil && len(fn.Recv.List) > 0 && len(fn.Recv.List[0].Names) > 0 {
		recvIdent = fn.Recv.List[0].Names[0].Name
	}
	out := &epochFunc{
		key:      fmt.Sprintf("%s:%s", f.Rel, fn.Name.Name),
		name:     fn.Name.Name,
		pkgPath:  f.Pkg,
		recvType: invariants.ReceiverType(fn),
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if (node.Op == token.EQL || node.Op == token.NEQ) &&
				!isConstantEpochOperand(node.X) && !isConstantEpochOperand(node.Y) &&
				(namesEpoch(node.X) || namesEpoch(node.Y)) {
				out.comparesEpochs = true
			}
		case *ast.CallExpr:
			if pkgPath, selName, ok := f.Qualified(node.Fun); ok {
				switch {
				case pkgPath == repochangePkg && selName == "EpochCurrent":
					out.comparesEpochs = true
				case pkgPath == repochangePkg && (selName == "Coverage" || selName == "DirWatched"):
					out.consults = true
				case selName != "":
					out.calls = append(out.calls, epochCall{name: selName, pkgPath: pkgPath})
				}
				return true
			}
			switch fun := ast.Unparen(node.Fun).(type) {
			case *ast.Ident:
				out.calls = append(out.calls, epochCall{name: fun.Name, pkgPath: f.Pkg})
			case *ast.SelectorExpr:
				if id, ok := fun.X.(*ast.Ident); ok && recvIdent != "" && id.Name == recvIdent && out.recvType != "" {
					out.calls = append(out.calls, epochCall{name: fun.Sel.Name, pkgPath: f.Pkg, selfReceiver: out.recvType})
				}
			}
		}
		return true
	})
	return out
}

// coverageConsultingFuncs propagates watch-coverage consultation only along
// resolved exact callees (type-checked *types.Func for host files, or exact
// package/self-receiver callees for non-host build-tagged files).
func coverageConsultingFuncs(funcs []*epochFunc) map[*epochFunc]bool {
	byObj := make(map[*types.Func]*epochFunc, len(funcs))
	byPkgFunc := map[string][]*epochFunc{}
	byRecvMethod := map[string][]*epochFunc{}
	for _, fn := range funcs {
		if fn.obj != nil {
			byObj[fn.obj] = fn
		}
		if fn.recvType == "" {
			byPkgFunc[fn.pkgPath+"."+fn.name] = append(byPkgFunc[fn.pkgPath+"."+fn.name], fn)
		} else {
			byRecvMethod[fn.pkgPath+"."+fn.recvType+"."+fn.name] = append(byRecvMethod[fn.pkgPath+"."+fn.recvType+"."+fn.name], fn)
		}
	}
	resolve := func(call epochCall) []*epochFunc {
		if call.obj != nil {
			if target := byObj[call.obj]; target != nil {
				return []*epochFunc{target}
			}
			return nil
		}
		if call.selfReceiver != "" {
			return byRecvMethod[call.pkgPath+"."+call.selfReceiver+"."+call.name]
		}
		if call.pkgPath != "" && call.name != "" {
			return byPkgFunc[call.pkgPath+"."+call.name]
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
				for _, target := range resolve(call) {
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
