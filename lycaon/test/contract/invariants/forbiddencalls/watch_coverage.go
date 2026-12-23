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
	// A truncated watch stops the epoch moving without reporting it, so epoch
	// equality is trusted only after consulting repochange.Coverage or
	// DirWatched at the grain of the claim.
	Name:  "epoch-fast-paths-consult-watch-coverage",
	Claim: "A truncated watch can miss changes, so code that compares worktree generations or inventory tokens must reach a watch coverage check.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/repochange", "Epoch"),
		invariants.Func("internal/repochange", "EpochCurrent"),
		invariants.Func("internal/repochange", "Coverage"),
		invariants.Func("internal/repochange", "DirWatched"),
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
	// The credential stream has its own watcher, so worktree coverage says
	// nothing about it. Reading a sampled CredentialWatchCoverage counts.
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
		epoch := r.TypedPackage("internal/repochange").Types.Scope().Lookup("Epoch")
		if epoch == nil {
			r.Fatalf("repochange.Epoch is unavailable on this platform")
		}
		var funcs []*epochFunc
		reachable := map[*types.Package]bool{}
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			relevant := hasWorktreeDependency(pkg.Types, reachable)
			for _, f := range pkg.Files {
				if relevant {
					f.Funcs(func(fn *ast.FuncDecl) {
						funcs = append(funcs, inspectEpochFunc(r, pkg.Info, f, fn, epoch.Type()))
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

func inspectEpochFunc(r *invariants.Run, info *types.Info, file *invariants.GoFile, fn *ast.FuncDecl, generation types.Type) *epochFunc {
	id, _, _ := invariants.IdentityOf(info.Defs[fn.Name])
	out := &epochFunc{key: file.Rel + ":" + invariants.FuncName(fn), id: id}
	reader := generationReader{info: info, generation: generation}
	reader.trackLocals(fn.Body)
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.Ident:
			if obj := info.Uses[node]; obj != nil && namedType(obj.Type(), repochangePath, "CredentialWatchCoverage") {
				out.credential.covered = true
			}
		case *ast.BinaryExpr:
			if (node.Op == token.EQL || node.Op == token.NEQ) && reader.compares(r, file, node) {
				out.worktree.trusts = node.Pos()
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
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if (node.Op == token.EQL || node.Op == token.NEQ) &&
				!constantSyntax(node.X) && !constantSyntax(node.Y) && (namesEpoch(node.X) || namesEpoch(node.Y)) {
				out.worktree.trusts = node.Pos()
			}
		case *ast.CallExpr:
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

// generationReader recognizes expressions that carry a worktree generation,
// including locals assigned from one.
type generationReader struct {
	info       *types.Info
	generation types.Type
	locals     map[types.Object]bool
}

func (g *generationReader) trackLocals(body *ast.BlockStmt) {
	g.locals = map[types.Object]bool{}
	mark := func(name, value ast.Expr) bool {
		id, ok := ast.Unparen(name).(*ast.Ident)
		if !ok || id.Name == "_" || !g.carries(value) {
			return false
		}
		obj := g.info.ObjectOf(id)
		if obj == nil || g.locals[obj] {
			return false
		}
		g.locals[obj] = true
		return true
	}
	for changed := true; changed; {
		changed = false
		ast.Inspect(body, func(n ast.Node) bool {
			switch stmt := n.(type) {
			case *ast.AssignStmt:
				if len(stmt.Lhs) == len(stmt.Rhs) {
					for i, lhs := range stmt.Lhs {
						changed = mark(lhs, stmt.Rhs[i]) || changed
					}
				}
			case *ast.ValueSpec:
				if len(stmt.Names) == len(stmt.Values) {
					for i, name := range stmt.Names {
						changed = mark(name, stmt.Values[i]) || changed
					}
				}
			}
			return true
		})
	}
}

// compares reports an equality between generations or their fields. A
// different epoch type or a presence check cannot establish freshness.
func (g *generationReader) compares(r *invariants.Run, file *invariants.GoFile, expr *ast.BinaryExpr) bool {
	carries := false
	for _, operand := range []ast.Expr{expr.X, expr.Y} {
		typ := g.info.TypeOf(operand)
		if typ == nil || typ == types.Typ[types.Invalid] {
			if file.Imports("C") {
				continue // a C value is never a worktree generation
			}
			r.Fatalf("%s: comparison operand has no resolved type", file.Site(operand.Pos()))
		}
		if g.info.Types[operand].Value != nil || typ == types.Typ[types.UntypedNil] {
			return false
		}
		carries = carries || g.carries(operand)
	}
	return carries
}

func (g *generationReader) carries(expr ast.Expr) bool {
	expr = ast.Unparen(expr)
	if typ := g.info.TypeOf(expr); typ != nil && types.Identical(pointee(typ), g.generation) {
		return true
	}
	switch e := expr.(type) {
	case *ast.Ident:
		return g.locals[g.info.Uses[e]]
	case *ast.SelectorExpr:
		return worktreeField(g.info, e, g.generation)
	}
	return false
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

// Source inventory persists the ChangeToken of worktree generations as a
// string. Compare the declaring type as well as the field name.
func worktreeField(info *types.Info, sel *ast.SelectorExpr, generation types.Type) bool {
	if info.Selections[sel] == nil {
		return false
	}
	t := pointee(info.TypeOf(sel.X))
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
		return field == "EpochBootID" || field == "WorktreeEpoch" || field == "FirstWorktreeEpoch"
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
	{Key: "internal/repochange/bus.go:epochSequence.publicationAfter", Reason: "finds the publication in flight for the next generation so a caller can wait for it; it reuses nothing"},
	{Key: "internal/repochange/credential_epoch.go:CredentialEpochCurrentByKey", Reason: "the pre-resolved-key credential-stream primitive itself; coverage is a separate question its callers ask"},
	{Key: "internal/repochange/debounce.go:debouncer.NotifyOpeningResync", Reason: "records opening epoch reservation and gaps in a notification batch; cache consumers separately verify observation coverage"},
	{Key: "internal/repochange/debounce.go:debouncer.NotifyWorktreeChangesWithCause", Reason: "records gaps in a notification batch; cache consumers separately verify observation coverage"},
	{Key: "internal/repochange/debounce.go:debouncer.pendingChangesAfterByKey", Reason: "inspects active debounced generations strictly after since; callers separately verify observation coverage"},
	{Key: "internal/repochange/opening_provenance.go:Event.PureOpening", Reason: "verifies boot identity consistency on an event's opening provenance; cache consumers separately verify observation coverage"},
	{Key: "internal/repochange/epoch_continuity.go:Event.ContiguousAfter", Reason: "checks event stream continuity; consumers separately verify observation coverage"},
	{Key: "internal/repochange/notify.go:EpochCurrent", Reason: "the primitive itself; coverage is a separate question its callers ask"},
	{Key: "internal/repochange/notify.go:EpochCurrentByKey", Reason: "the pre-resolved-key primitive itself; coverage is a separate question its callers ask"},
	{Key: "internal/sourcecatalog/store_core.go:storeCore.settleEpoch", Reason: "records the epoch a completed pass observed and queues known concurrent changes; openStore owns reuse and consults coverage with a bounded validation age"},
	{Key: "internal/sourcecatalog/store_core.go:storeCore.sweptThrough", Reason: "deduplicates invalidations covered by a full sweep of this root; openStore separately checks watch coverage before reuse"},
	{Key: "internal/sourceledger/inventory.go:Inventory.InventoryState", Reason: "reports whether the completed inventory matches the requested one; the decision to refresh belongs to EnsureInventory, which consults coverage"},
}
