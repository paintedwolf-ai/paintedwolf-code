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
		for _, pkg := range r.TypedPackages(invariants.Source...) {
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

type epochFunc struct {
	key        string
	id         invariants.Identity
	comparison token.Pos
	consults   bool
	calls      []invariants.Identity
}

func inspectEpochFunc(r *invariants.Run, typesInfo *types.Info, file *invariants.GoFile, fn *ast.FuncDecl, generation types.Type) *epochFunc {
	const watch = "github.com/lycaon/lycaon/internal/repochange"
	id, _, _ := invariants.IdentityOf(typesInfo.Defs[fn.Name])
	info := &epochFunc{key: file.Rel + ":" + fn.Name.Name, id: id}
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
		if sel, ok := ast.Unparen(operand).(*ast.SelectorExpr); ok && types.Identical(info.TypeOf(sel.X), generation) {
			usesGeneration = true
		}
	}
	return usesGeneration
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
	{Key: "internal/search/code_progress.go:candidatePageScan", Reason: "rejects splicing generations; the sole caller resolves each page via openStore, which checks watch coverage, or a fresh dependency index that reconciles before reading"},
	{Key: "internal/app/sessions/credential_index.go:current", Reason: "consults repochange.Coverage through the index's injected coverage func"},
	{Key: "internal/app/sessions/credential_index.go:next", Reason: "consults repochange.Coverage through the index's injected coverage func"},
	{Key: "internal/briefingstore/store.go:checkEpoch", Reason: "compares SQLite briefing cache_epoch invalidation counter, not filesystem watch state"},
	{Key: "internal/briefingstore/targets.go:Resolve", Reason: "compares SQLite briefing cache_epoch invalidation counter, not filesystem watch state"},
	{Key: "internal/browser/timeline_record.go:sampleRegions", Reason: "compares in-page DOM geometry counter, not filesystem watch state"},
	{Key: "internal/editordoc/service.go:projectionVector", Reason: "compares retained CRDT replica identity to select a differential update; source freshness is established by the observed document open"},
	{Key: "internal/sourceledger/publication_authorship.go:recordPublicationAuthorship", Reason: "compares CRDT identity epochs on retained document versions, not filesystem observation freshness"},
	{Key: "internal/sourceledger/recorded_text_authors.go:recordedTextAuthors", Reason: "compares CRDT identity epochs on immutable retained versions, not filesystem observation freshness"},
	{Key: "internal/repochange/debounce.go:NotifyWorktreeChanges", Reason: "records gaps in a notification batch; cache consumers separately verify observation coverage"},
	{Key: "internal/repochange/epoch_continuity.go:ContiguousAfter", Reason: "checks event stream continuity; consumers separately verify observation coverage"},
	{Key: "internal/repochange/notify.go:EpochCurrent", Reason: "the primitive itself; coverage is a separate question its callers ask"},
	{Key: "internal/repochange/publication.go:PublicationAfter", Reason: "looks up an in-flight notification in the current process; cache consumers separately verify observation coverage"},
	{Key: "internal/sourcecatalog/refresh.go:buildRoot", Reason: "the comparison rejects a catalog build whose tree moved under it; it reuses nothing, and any consumer of the stamped generation is the one that must trust it"},
	{Key: "internal/sourcecatalog/store_core.go:settleEpoch", Reason: "records the epoch a completed pass observed and queues known concurrent changes; openStore owns reuse and consults coverage with a bounded validation age"},
	{Key: "internal/sourceledger/inventory.go:InventoryState", Reason: "reports whether the completed inventory matches the requested one; the decision to refresh belongs to EnsureInventory, which consults coverage"},
}
