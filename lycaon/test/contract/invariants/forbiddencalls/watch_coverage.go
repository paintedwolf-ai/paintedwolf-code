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
			if fn.worktree.trusts.IsValid() && !fn.worktree.covered {
				r.ReportAt(fn.worktree.trusts, fn.key, "%s trusts epoch equality without repochange.Coverage or DirWatched", fn.key)
			}
		}
	},
}, {
	// Reading a sampled CredentialWatchCoverage counts.
	Name:  "credential-epochs-consult-credential-coverage",
	Claim: "The credential stream has its own watcher, so code that trusts a credential epoch must reach a credential coverage check; worktree coverage does not count.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/repochange", "CredentialEpochCurrentByKey"),
		invariants.Func("internal/repochange", "CurrentCredentialEpochByKey"),
		invariants.Func("internal/repochange", "CredentialCoverage"),
		invariants.Decl("internal/repochange", "CredentialWatchCoverage"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/repochange/credential_epoch.go:CredentialEpochCurrentByKey", Reason: "the pre-resolved-key credential-stream primitive itself; coverage is a separate question its callers ask"},
	},
	Check: func(r *invariants.Run) {
		consumers := 0
		for _, fn := range epochFuncs(r) {
			if !fn.credential.trusts.IsValid() {
				continue
			}
			if fn.id.Pkg != repochangePath {
				consumers++
			}
			if !fn.credential.covered {
				r.ReportAt(fn.credential.trusts, fn.key, "%s trusts credential epoch equality without credential watch coverage", fn.key)
			}
		}
		r.Expect(consumers, "functions outside repochange that read credential epochs")
	},
}}

// epochTrust records where a function relies on one watch stream's epoch and
// whether it can reach that stream's coverage check.
type epochTrust struct {
	trusts  token.Pos
	covered bool
}

type epochFunc struct {
	key        string
	id         invariants.Identity
	worktree   epochTrust
	credential epochTrust
	calls      []invariants.Identity
}

// epochFuncs inspects every function that can reach the watch packages. Files
// this host does not build are read from syntax.
func epochFuncs(r *invariants.Run) []*epochFunc {
	return invariants.RunPart(r, "epoch trusting functions", func(r *invariants.Run) ([]*epochFunc, error) {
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
		propagateWatchCoverage(funcs, func(fn *epochFunc) *bool { return &fn.worktree.covered })
		propagateWatchCoverage(funcs, func(fn *epochFunc) *bool { return &fn.credential.covered })
		return funcs, nil
	})
}

// visitCall records what a call says about either watch stream.
func (fn *epochFunc) visitCall(callee invariants.Identity, pos token.Pos) {
	if callee.Pkg == repochangePath && callee.Recv == "" {
		switch callee.Name {
		case "EpochCurrent", "EpochCurrentByKey":
			fn.worktree.trusts = pos
			return
		case "Coverage", "DirWatched":
			fn.worktree.covered = true
			return
		case "CredentialEpochCurrentByKey", "CurrentCredentialEpochByKey":
			fn.credential.trusts = pos
			return
		case "CredentialCoverage":
			fn.credential.covered = true
			return
		}
	}
	fn.calls = append(fn.calls, callee)
}

func inspectEpochFunc(r *invariants.Run, info *types.Info, file *invariants.GoFile, fn *ast.FuncDecl, flow *epochFlow) *epochFunc {
	id, _, _ := invariants.IdentityOf(info.Defs[fn.Name])
	out := &epochFunc{key: file.Rel + ":" + invariants.FuncName(fn), id: id}
	reads := lookups(info, fn.Body)
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		for _, pair := range comparedPairs(n, isComparisonCall(info)) {
			if flow.compares(r, info, file, pair) {
				out.worktree.trusts = n.Pos()
			}
		}
		switch node := n.(type) {
		case *ast.IndexExpr:
			if reads[node] && flow.compares(r, info, file, [2]ast.Expr{node.Index, node.Index}) {
				out.worktree.trusts = n.Pos()
			}
		case *ast.Ident:
			if obj := info.Uses[node]; obj != nil && namedType(obj.Type(), repochangePath, "CredentialWatchCoverage") {
				out.credential.covered = true
			}
		case *ast.CallExpr:
			if res := r.ResolveCall(file, node); res.IsResolved() {
				out.visitCall(res.Object, node.Pos())
			}
		}
		return true
	})
	return out
}

// inspectUnbuiltEpochFunc reads a file another platform builds. Without types
// an epoch is recognized by name, and only package functions and methods on
// the enclosing receiver are followed.
func inspectUnbuiltEpochFunc(r *invariants.Run, f *invariants.GoFile, fn *ast.FuncDecl) *epochFunc {
	recv := invariants.ReceiverType(fn)
	out := &epochFunc{
		key: f.Rel + ":" + invariants.FuncName(fn),
		id:  invariants.Identity{Pkg: f.Pkg, Recv: recv, Name: fn.Name.Name},
	}
	recvName := ""
	if fn.Recv != nil && len(fn.Recv.List) > 0 && len(fn.Recv.List[0].Names) > 0 {
		recvName = fn.Recv.List[0].Names[0].Name
	}
	isComparison := func(call *ast.CallExpr) bool {
		sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
		if !ok {
			return false
		}
		pkg, ok := qualifier(r, f, sel)
		return ok && comparisonCalls[pkg+"."+sel.Sel.Name]
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		for _, pair := range comparedPairs(n, isComparison) {
			if !constantSyntax(pair[0]) && !constantSyntax(pair[1]) && (namesEpoch(pair[0]) || namesEpoch(pair[1])) {
				out.worktree.trusts = n.Pos()
			}
		}
		if node, ok := n.(*ast.CallExpr); ok {
			switch fun := ast.Unparen(node.Fun).(type) {
			case *ast.Ident:
				out.visitCall(invariants.Identity{Pkg: f.Pkg, Name: fun.Name}, node.Pos())
			case *ast.SelectorExpr:
				if x, ok := ast.Unparen(fun.X).(*ast.Ident); ok && recv != "" && x.Name == recvName {
					out.visitCall(invariants.Identity{Pkg: f.Pkg, Recv: recv, Name: fun.Sel.Name}, node.Pos())
				} else if pkg, ok := qualifier(r, f, fun); ok {
					out.visitCall(invariants.Identity{Pkg: pkg, Name: fun.Sel.Name}, node.Pos())
				}
			}
		}
		return true
	})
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

func namedType(t types.Type, pkg, name string) bool {
	named, ok := pointee(t).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == pkg && named.Obj().Name() == name
}

// Follow declared call edges backwards. Receiver identity matters even when
// two methods in the same package have the same name and signature.
func propagateWatchCoverage(funcs []*epochFunc, covered func(*epochFunc) *bool) {
	callers := map[invariants.Identity][]*epochFunc{}
	var queue []*epochFunc
	for _, fn := range funcs {
		if *covered(fn) {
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
			if mark := covered(caller); !*mark {
				*mark = true
				queue = append(queue, caller)
			}
		}
	}
}

// epochTrustExemptions document checks whose callers own watch freshness.
var epochTrustExemptions = []invariants.Exemption{
	{Key: "internal/app/sessions/credential_index.go:credentialIndex.nextStreamStepLocked", Reason: "compares shared-stream epochs under the root's sampled credential watch coverage; the credential watcher, not the catalog, owns coverage for credential roots"},
	{Key: "internal/app/sessions/credential_index_batch.go:credentialPendingStream.enqueue", Reason: "deduplicates identical epoch deliveries in a pending batch; does not trust epoch equality for freshness"},
	{Key: "internal/app/sessions/credential_index_batch.go:credentialPendingStream.collapseToOverflow", Reason: "keeps the newest epoch when a full queue collapses; an overflowed stream is always scanned in full"},
	{Key: "internal/app/sessions/credential_index_batch.go:credentialPendingStream.recordOverflowEpoch", Reason: "keeps the newest epoch of an overflowed stream, which is always scanned in full"},
	{Key: "internal/app/sessions/credential_index_batch.go:freezeContiguousBatchLocked", Reason: "drops queued events the root already applied; classifying the rest uses the sampled credential watch coverage it is given"},
	{Key: "internal/app/sessions/credential_index_batch.go:drainIrrelevantPrefixLocked", Reason: "drops queued events the root already applied and passes only events proven irrelevant; it reuses no scan"},
	{Key: "internal/app/sessions/credential_index_batch.go:credentialPendingStream.discardUpTo", Reason: "discards pre-cut queued events during a fresh full scan cut; does not trust epoch equality for freshness"},
	{Key: "internal/app/sessions/credential_index_coverage.go:credentialIndex.currentLocked", Reason: "compares shared-stream epochs under the root's sampled credential watch coverage; the credential watcher, not the catalog, owns coverage for credential roots"},
	{Key: "internal/app/sessions/credential_index_coverage.go:credentialIndex.proofStillValidLocked", Reason: "compares shared-stream epochs under the root's resampled credential watch coverage; the credential watcher, not the catalog, owns coverage for credential roots"},
	{Key: "internal/app/sessions/credential_index_coverage.go:canSuppressOpeningLocked", Reason: "requires complete credential watch coverage from the same watcher, with no loss since, before it compares boot identity"},
	{Key: "internal/app/sessions/credential_index_roots.go:containsValidProof", Reason: "matches an already-verified pendingIrrelevantProof entry within projectCurrent after post-probe coverage resampling"},
	{Key: "internal/backgroundwork/broker.go:Broker.Acquire", Reason: "drops a queued request once one with the same key and a newer epoch waits; it reuses no result"},
	{Key: "internal/repochange/bus.go:epochSequence.publicationAfter", Reason: "finds the publication in flight for the next generation so a caller can wait for it; it reuses nothing"},
	{Key: "internal/repochange/credential_epoch.go:CredentialEpochCurrentByKey", Reason: "the pre-resolved-key credential-stream primitive itself; coverage is a separate question its callers ask"},
	{Key: "internal/repochange/debounce.go:debouncer.NotifyOpeningResync", Reason: "records opening epoch reservation and gaps in a notification batch; cache consumers separately verify observation coverage"},
	{Key: "internal/repochange/debounce.go:debouncer.NotifyWorktreeChangesWithCause", Reason: "records gaps in a notification batch; cache consumers separately verify observation coverage"},
	{Key: "internal/repochange/debounce.go:debouncer.pendingChangesAfterByKey", Reason: "inspects active debounced generations strictly after since; callers separately verify observation coverage"},
	{Key: "internal/repochange/opening_provenance.go:Event.PureOpening", Reason: "verifies boot identity consistency on an event's opening provenance; cache consumers separately verify observation coverage"},
	{Key: "internal/repochange/epoch_continuity.go:Event.ContiguousAfter", Reason: "checks event stream continuity; consumers separately verify observation coverage"},
	{Key: "internal/repochange/notify.go:EpochCurrent", Reason: "the primitive itself; coverage is a separate question its callers ask"},
	{Key: "internal/repochange/notify.go:EpochCurrentByKey", Reason: "the pre-resolved-key primitive itself; coverage is a separate question its callers ask"},
	{Key: "internal/sourcecatalog/declindex/store.go:Store.matchesCoverage", Reason: "requires a valid proof before it compares; a proof is valid only through CleanIndex.ValidateCoverage or a Query.WatchState that Catalog built after repochange.Coverage"},
	{Key: "internal/sourcecatalog/declindex/store.go:coverageProof.current", Reason: "asks CleanIndex.ValidateCoverage or Query.WatchState for a new proof and compares it with the one in hand; Catalog builds a watch proof after repochange.Coverage"},
	{Key: "internal/sourcecatalog/refresh.go:sameCatalogMaterial", Reason: "compares a catalog with the one just rebuilt to keep its revision number; the entries must be equal too, and the new catalog is used either way"},
	{Key: "internal/sourcecatalog/store_core.go:storeCore.settleEpoch", Reason: "records the epoch a completed pass observed and queues known concurrent changes; openStore owns reuse and consults coverage with a bounded validation age"},
	{Key: "internal/sourcecatalog/store_core.go:storeCore.sweptThrough", Reason: "deduplicates invalidations covered by a full sweep of this root; openStore separately checks watch coverage before reuse"},
	{Key: "internal/sourcecatalog/structural_directory_workspace.go:structuralDirectoryWorkspace.Set", Reason: "skips writing a directory record identical to the stored one; it reuses no listing"},
	{Key: "internal/sourcecatalog/structural_publication.go:structuralBuilder.rebase", Reason: "detects a directory that another reader listed during a bulk scan so the scan does not overwrite it; every such directory stays marked for repair"},
	{Key: "internal/sourcecatalog/structural_publication.go:structuralBuilder.foregroundEdgeRetired", Reason: "detects a parent that another reader listed during a bulk scan and looks the child up in that listing; an equal observation retires nothing"},
	{Key: "internal/sourcecatalog/structural_publication_diff.go:diffDirectoryItems", Reason: "lists the directory records that differ between two generations; it does not decide whether either is current"},
	{Key: "internal/sourceledger/inventory.go:Inventory.InventoryState", Reason: "reports whether the completed inventory matches the requested one; the decision to refresh belongs to EnsureInventory, which consults coverage"},
}
