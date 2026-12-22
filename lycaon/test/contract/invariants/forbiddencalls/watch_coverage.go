package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var watchCoverage = []invariants.Invariant{{
	// A truncated watch stops the epoch moving without reporting it, so epoch
	// equality is trusted only after consulting repochange.Coverage or
	// DirWatched at the grain of the claim.
	Name:  "epoch-fast-paths-consult-watch-coverage",
	Claim: "A truncated watch stops the epoch moving without reporting it, so epoch equality is trusted only after consulting repochange.Coverage or DirWatched at the grain of the claim.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/repochange", "Epoch"),
		invariants.Func("internal/repochange", "EpochCurrent"),
		invariants.Func("internal/repochange", "Coverage"),
		invariants.Func("internal/repochange", "DirWatched"),
	},
	Exempt: epochTrustExemptions,
	Check: func(r *invariants.Run) {
		epoch := r.TypedPackage("internal/repochange").Types.Scope().Lookup("Epoch")
		if epoch == nil {
			r.Fatalf("repochange.Epoch is unavailable on this platform")
		}
		generation := epoch.Type()
		var funcs []*epochFunc
		reachable := map[*types.Package]bool{}
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			if !hasWorktreeDependency(pkg.Types, reachable) {
				continue
			}
			for _, f := range pkg.Files {
				f.Funcs(func(fn *ast.FuncDecl) {
					info := inspectEpochFunc(r, pkg.Info, f, fn, generation)
					funcs = append(funcs, info)
				})
			}
		}
		propagateWatchCoverage(funcs)
		for _, fn := range funcs {
			if fn.comparison.IsValid() && !fn.consults {
				r.ReportAt(fn.comparison, fn.key, "%s trusts epoch equality without repochange.Coverage or DirWatched", fn.key)
			}
		}
	},
}}

const internalPath = "github.com/lycaon/lycaon/internal/"

// An epoch can arrive through another package's result type, even without
// a direct import. Packages with no import path to either the epoch or its
// stored inventory token cannot compare them or reach the watch methods.
func hasWorktreeDependency(pkg *types.Package, memo map[*types.Package]bool) bool {
	if result, seen := memo[pkg]; seen {
		return result
	}
	if pkg.Path() == internalPath+"repochange" || pkg.Path() == internalPath+"db" || pkg.Path() == internalPath+"sourceledger" {
		return true
	}
	memo[pkg] = false
	for _, dep := range pkg.Imports() {
		if hasWorktreeDependency(dep, memo) {
			memo[pkg] = true
			break
		}
	}
	return memo[pkg]
}

type epochFunc struct {
	key        string
	id         invariants.Identity
	comparison token.Pos
	consults   bool
	calls      []invariants.Identity
}

func inspectEpochFunc(r *invariants.Run, typesInfo *types.Info, file *invariants.GoFile, fn *ast.FuncDecl, generation types.Type) *epochFunc {
	const watch = internalPath + "repochange"
	id, _, _ := invariants.IdentityOf(typesInfo.Defs[fn.Name])
	info := &epochFunc{key: file.Rel + ":" + invariants.FuncName(fn), id: id}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if node.Op != token.EQL && node.Op != token.NEQ {
				break
			}
			if comparesGeneration(r, file, typesInfo, generation, node) {
				info.comparison = node.Pos()
			}
		case *ast.CallExpr:
			res := r.ResolveCall(file, node)
			if !res.IsResolved() {
				break
			}
			switch {
			case res.Object.Is(watch, "EpochCurrent"):
				info.comparison = node.Pos()
			case res.Object.Is(watch, "Coverage"), res.Object.Is(watch, "DirWatched"):
				info.consults = true
			default:
				info.calls = append(info.calls, res.Object)
			}
		}
		return true
	})
	return info
}

// Generation equality includes comparisons of the worktree epoch's fields.
// A different epoch type or a presence check cannot establish freshness.
func comparesGeneration(r *invariants.Run, file *invariants.GoFile, info *types.Info, generation types.Type, expr *ast.BinaryExpr) bool {
	usesGeneration := false
	for _, operand := range []ast.Expr{expr.X, expr.Y} {
		typ := info.TypeOf(operand)
		if typ == nil || typ == types.Typ[types.Invalid] {
			r.ReportAt(operand.Pos(), file.Site(operand.Pos())+":unknown-operand", "comparison operand has no resolved type")
			return false
		}
		if info.Types[operand].Value != nil || typ == types.Typ[types.UntypedNil] {
			return false
		}
		if types.Identical(typ, generation) {
			usesGeneration = true
		}
		if sel, ok := ast.Unparen(operand).(*ast.SelectorExpr); ok && worktreeField(info, sel, generation) {
			usesGeneration = true
		}
	}
	return usesGeneration
}

// Source inventory persists the ChangeToken of worktree generations as a
// string. Compare the declaring type as well as the field name.
func worktreeField(info *types.Info, sel *ast.SelectorExpr, generation types.Type) bool {
	if info.Selections[sel] == nil {
		return false
	}
	t := types.Unalias(info.TypeOf(sel.X))
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	if types.Identical(t, generation) {
		return true
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	field := sel.Sel.Name
	switch named.Obj().Pkg().Path() + "." + named.Obj().Name() {
	case internalPath + "repochange.Event":
		return field == "EpochBootID" || field == "WorktreeEpoch" || field == "FirstWorktreeEpoch" || field == "OpenedEpoch"
	case internalPath + "sourceledger.InventoryState":
		return field == "EpochToken"
	case internalPath + "sourceledger.InventoryRequest":
		return field == "requestedEpoch"
	case internalPath + "db.GetSourceInventoryStateRow", internalPath + "db.SourceInventoryState":
		return field == "CompletedEpoch" || field == "RequestedEpoch"
	}
	return false
}

// Follow declared call edges backwards. Receiver identity matters even when
// two methods in the same package have the same name and signature.
func propagateWatchCoverage(funcs []*epochFunc) {
	callers := map[invariants.Identity][]*epochFunc{}
	var queue []*epochFunc
	for _, fn := range funcs {
		if fn.consults {
			queue = append(queue, fn)
		}
		for _, target := range fn.calls {
			callers[target] = append(callers[target], fn)
		}
	}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		for _, caller := range callers[next.id] {
			if !caller.consults {
				caller.consults = true
				queue = append(queue, caller)
			}
		}
	}
}

// epochTrustExemptions document checks whose callers own watch freshness.
var epochTrustExemptions = []invariants.Exemption{
	{Key: "internal/sourcecatalog/store_core.go:storeCore.sweptThrough", Reason: "deduplicates invalidations covered by a full sweep of this root; openStore separately checks watch coverage before reuse"},
	{Key: "internal/search/code_progress.go:CodeExecutor.candidatePageScan", Reason: "rejects splicing generations; the sole caller resolves each page via openStore, which checks watch coverage, or a fresh dependency index that reconciles before reading"},
	{Key: "internal/app/sessions/credential_index.go:credentialIndex.current", Reason: "consults repochange.Coverage through the index's injected coverage func"},
	{Key: "internal/app/sessions/credential_index.go:credentialIndex.next", Reason: "consults repochange.Coverage through the index's injected coverage func"},
	{Key: "internal/repochange/debounce.go:debouncer.NotifyWorktreeChanges", Reason: "records gaps in a notification batch; cache consumers separately verify observation coverage"},
	{Key: "internal/repochange/epoch_continuity.go:Event.ContiguousAfter", Reason: "checks event stream continuity; consumers separately verify observation coverage"},
	{Key: "internal/repochange/notify.go:EpochCurrent", Reason: "the primitive itself; coverage is a separate question its callers ask"},
	{Key: "internal/repochange/publication.go:PublicationAfter", Reason: "looks up an in-flight notification in the current process; cache consumers separately verify observation coverage"},
	{Key: "internal/sourcecatalog/store_core.go:storeCore.settleEpoch", Reason: "records the epoch a completed pass observed and queues known concurrent changes; openStore owns reuse and consults coverage with a bounded validation age"},
	{Key: "internal/sourceledger/inventory.go:Inventory.InventoryState", Reason: "reports whether the completed inventory matches the requested one; the decision to refresh belongs to EnsureInventory, which consults coverage"},
}
