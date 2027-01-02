package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	internalPath   = "github.com/lycaon/lycaon/internal/"
	repochangePath = internalPath + "repochange"
)

var watchCoverage = []invariants.Invariant{{
	Name:  "epoch-fast-paths-consult-watch-coverage",
	Claim: "A truncated watch can miss changes, so code that compares worktree generations or inventory tokens must reach a watch coverage check.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/repochange", "Epoch"),
		invariants.Func("internal/repochange", "EpochCurrent"),
		invariants.Func("internal/repochange", "Coverage"),
		invariants.Func("internal/repochange", "DirWatched"),
		invariants.Func("internal/sourcesnapshot", "ChangeToken"),
	},
	Exempt: epochTrustExemptions,
	Check: func(r *invariants.Run) {
		for _, fn := range epochFuncs(r) {
			if fn.trusts.IsValid() && !fn.covered {
				r.ReportAt(fn.trusts, invariants.ID{Call: "check", Finding: "violation", Key: fn.key}, "%s trusts epoch equality without repochange.Coverage or DirWatched", fn.key)
			}
		}
	},
}}

// epochFunc records where a function relies on a watch epoch and whether it can
// reach a watch coverage check.
type epochFunc struct {
	key     string
	id      invariants.Identity
	unbuilt bool
	trusts  token.Pos
	covered bool
	calls   []invariants.Identity
}

// epochFuncs inspects every function that can reach the watch packages. Files
// this host does not build are read from syntax.
func epochFuncs(r *invariants.Run) []*epochFunc {
	return invariants.FamilyRunPart(r, "epoch trusting functions", func(r *invariants.Run) ([]*epochFunc, error) {
		pkgs := r.TypedPackages(invariants.Source...)
		flow := newEpochFlow(r, pkgs)
		var funcs []*epochFunc
		reachable := map[*types.Package]bool{}
		for _, pkg := range pkgs {
			relevant := flow.reaches(pkg.Types, reachable)
			for _, f := range pkg.Files {
				if relevant {
					f.Funcs(func(fn *ast.FuncDecl) {
						funcs = append(funcs, inspectEpochFunc(r, pkg.Info, f, fn, flow))
					})
				}
			}
		}
		built := builtFiles(r)
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			if !built[f.Rel] {
				f.Funcs(func(fn *ast.FuncDecl) { funcs = append(funcs, inspectUnbuiltEpochFunc(r, f, fn)) })
			}
		}
		propagateWatchCoverage(funcs)
		return funcs, nil
	})
}

// visitCall records what a call says about the watch.
func (fn *epochFunc) visitCall(callee invariants.Identity, pos token.Pos) {
	if callee.Pkg == repochangePath && callee.Recv == "" {
		switch callee.Name {
		case "EpochCurrent":
			fn.trusts = pos
			return
		case "Coverage", "DirWatched":
			fn.covered = true
			return
		}
	}
	fn.calls = append(fn.calls, callee)
}

func inspectEpochFunc(r *invariants.Run, info *types.Info, file *invariants.GoFile, fn *ast.FuncDecl, flow *epochFlow) *epochFunc {
	id, _, _ := invariants.IdentityOf(info.Defs[fn.Name])
	out := &epochFunc{key: file.Rel + ":" + invariants.FuncName(fn), id: id}
	// Do not credit coverage checks inside deferred/spawned goroutines or stored
	// function literals to the enclosing caller, while still flagging epoch trust.
	var walk func(node ast.Node, inClosure bool)
	walk = func(node ast.Node, inClosure bool) {
		if node == nil {
			return
		}
		ast.Inspect(node, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			if n != node {
				switch inner := n.(type) {
				case *ast.FuncLit:
					walk(inner.Body, true)
					return false
				case *ast.GoStmt:
					walk(inner.Call, true)
					return false
				}
			}
			for _, pair := range equalityPairs(n, isEqualityCall(info)) {
				if flow.compares(r, info, file, pair) {
					out.trusts = n.Pos()
				}
			}
			if call, ok := n.(*ast.CallExpr); ok {
				if res := r.ResolveCall(file, call); res.IsResolved() {
					if inClosure {
						if res.Object.Pkg == repochangePath && res.Object.Recv == "" && res.Object.Name == "EpochCurrent" {
							out.trusts = call.Pos()
						}
					} else {
						out.visitCall(res.Object, call.Pos())
					}
				}
			}
			return true
		})
	}
	walk(fn.Body, false)
	return out
}

// inspectUnbuiltEpochFunc reads a file another platform builds. Without types
// an epoch is recognized by name, and only package functions and methods on
// the enclosing receiver are followed.
func inspectUnbuiltEpochFunc(r *invariants.Run, f *invariants.GoFile, fn *ast.FuncDecl) *epochFunc {
	recv := invariants.ReceiverType(fn)
	out := &epochFunc{
		key:     f.Rel + ":" + invariants.FuncName(fn),
		id:      invariants.Identity{Pkg: f.Pkg, Recv: recv, Name: fn.Name.Name},
		unbuilt: true,
	}
	recvName := ""
	if fn.Recv != nil && len(fn.Recv.List) > 0 && len(fn.Recv.List[0].Names) > 0 {
		recvName = fn.Recv.List[0].Names[0].Name
	}
	isEqual := func(call *ast.CallExpr) bool {
		sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
		if !ok {
			return false
		}
		pkg, ok := qualifier(r, f, sel)
		return ok && equalityCalls[pkg+"."+sel.Sel.Name]
	}
	var walk func(node ast.Node, inClosure bool)
	walk = func(node ast.Node, inClosure bool) {
		if node == nil {
			return
		}
		ast.Inspect(node, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			if n != node {
				switch inner := n.(type) {
				case *ast.FuncLit:
					walk(inner.Body, true)
					return false
				case *ast.GoStmt:
					walk(inner.Call, true)
					return false
				}
			}
			for _, pair := range equalityPairs(n, isEqual) {
				if !constantSyntax(pair[0]) && !constantSyntax(pair[1]) && (namesEpoch(pair[0]) || namesEpoch(pair[1])) {
					out.trusts = n.Pos()
				}
			}
			if call, ok := n.(*ast.CallExpr); ok {
				var callee invariants.Identity
				var resolved bool
				switch fun := ast.Unparen(call.Fun).(type) {
				case *ast.Ident:
					callee, resolved = invariants.Identity{Pkg: f.Pkg, Name: fun.Name}, true
				case *ast.SelectorExpr:
					if x, ok := ast.Unparen(fun.X).(*ast.Ident); ok && recv != "" && x.Name == recvName {
						callee, resolved = invariants.Identity{Pkg: f.Pkg, Recv: recv, Name: fun.Sel.Name}, true
					} else if pkg, ok := qualifier(r, f, fun); ok {
						callee, resolved = invariants.Identity{Pkg: pkg, Name: fun.Sel.Name}, true
					}
				}
				if resolved {
					if inClosure {
						if callee.Pkg == repochangePath && callee.Recv == "" && callee.Name == "EpochCurrent" {
							out.trusts = call.Pos()
						}
					} else {
						out.visitCall(callee, call.Pos())
					}
				}
			}
			return true
		})
	}
	walk(fn.Body, false)
	return out
}

func constantSyntax(expr ast.Expr) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.BasicLit:
		return true
	case *ast.Ident:
		return e.Name == "nil"
	}
	return false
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

func pointee(t types.Type) types.Type {
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		return types.Unalias(ptr.Elem())
	}
	return t
}

// Follow declared call edges backwards. Receiver identity matters even when
// two methods in the same package have the same name and signature, and
// platform-specific variants (built vs unbuilt files) do not share coverage.
func propagateWatchCoverage(funcs []*epochFunc) {
	type variantKey struct {
		id      invariants.Identity
		unbuilt bool
	}
	declared := map[variantKey]bool{}
	for _, fn := range funcs {
		declared[variantKey{id: fn.id, unbuilt: fn.unbuilt}] = true
	}
	callers := map[variantKey][]*epochFunc{}
	var queue []*epochFunc
	for _, fn := range funcs {
		if fn.covered {
			queue = append(queue, fn)
		}
		for _, target := range fn.calls {
			// A file of another platform also calls what every platform builds.
			key := variantKey{id: target, unbuilt: fn.unbuilt}
			if !declared[key] {
				key.unbuilt = false
			}
			callers[key] = append(callers[key], fn)
		}
	}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		for _, caller := range callers[variantKey{id: next.id, unbuilt: next.unbuilt}] {
			if !caller.covered {
				caller.covered = true
				queue = append(queue, caller)
			}
		}
	}
}

// epochTrustExemptions document checks whose callers own watch freshness.
var epochTrustExemptions = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/observation/types.go:WatchEpoch.Before", Reason: "orders an observation or binding epoch against an opening resync fail-closed; non-opening truncations invalidate via RecordWatcherOverflow"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/debounce.go:debouncer.NotifyOpeningResync", Reason: "records opening epoch reservation and gaps in a notification batch; cache consumers separately verify observation coverage"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/debounce.go:debouncer.NotifyWorktreeChangesWithCause", Reason: "records gaps in a notification batch; cache consumers separately verify observation coverage"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/opening_provenance.go:Event.PureOpening", Reason: "verifies boot identity consistency on an event's opening provenance; cache consumers separately verify observation coverage"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/epoch_continuity.go:Event.ContiguousAfter", Reason: "checks event stream continuity; consumers separately verify observation coverage"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/notify.go:EpochCurrent", Reason: "the primitive itself; coverage is a separate question its callers ask"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/catalog.go:TreeStores.toDeclQuery", Reason: "consults repochange.Coverage and root.dirWatched before constructing a valid WatchProof; indirect call through closure hides the coverage call from direct-callee tracing"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/declindex/summary.go:Store.lookupWarmSummary", Reason: "compares a declWarmSummaryKey whose watchEpoch is populated only from a valid WatchProof built after repochange.Coverage"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/declindex/enumerate.go:Manager.enumerateStore", Reason: "records coverage only if the proof did not change during the scan; Catalog builds that proof after repochange.Coverage and hands it over through Query.WatchState"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/declindex/enumerate.go:Manager.revalidateCoverage", Reason: "asks for a new proof and compares it with the one the answer used; Catalog builds both after repochange.Coverage and hands them over through Query.WatchState"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/declindex/invalidation.go:Store.matchesCoverage", Reason: "requires a valid proof before it compares; Catalog makes a watch proof valid only after repochange.Coverage and hands it over through Query.WatchState"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/refresh.go:sameCatalogMaterial", Reason: "compares a catalog with the one just rebuilt to keep its revision number; the entries must be equal too, and the new catalog is used either way"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/store_core.go:storeCore.settleEpoch", Reason: "records the epoch a completed pass observed and queues known concurrent changes; openStore owns reuse and consults coverage with a bounded validation age"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/store_core.go:storeCore.sweptThrough", Reason: "deduplicates invalidations covered by a full sweep of this root; openStore separately checks watch coverage before reuse"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/structural_directory_workspace.go:structuralDirectoryWorkspace.Set", Reason: "skips writing a directory record identical to the stored one; it reuses no listing"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/structural_publication.go:structuralBuilder.rebase", Reason: "detects a directory that another reader listed during a bulk scan so the scan does not overwrite it; every such directory stays marked for repair"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/structural_publication.go:structuralBuilder.foregroundEdgeRetired", Reason: "detects a parent that another reader listed during a bulk scan and looks the child up in that listing; an equal observation retires nothing"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/structural_publication_diff.go:diffDirectoryItems", Reason: "lists the directory records that differ between two generations; it does not decide whether either is current"},
	{Call: "check", Finding: "violation", Key: "internal/sourceledger/inventory.go:Inventory.InventoryState", Reason: "reports whether the completed inventory matches the requested one; the decision to refresh belongs to EnsureInventory, which consults coverage"},
}
