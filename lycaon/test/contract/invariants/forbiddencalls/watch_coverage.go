package forbiddencalls

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

var watchCoverage = []invariants.Invariant{{
	// A truncated watch stops the epoch moving without reporting it, so epoch
	// equality is trusted only after consulting repochange.Coverage or
	// DirWatched at the grain of the claim. Credential-stream epochs are
	// trusted only with credential watch coverage: a call to
	// CredentialCoverage or a read of a CredentialWatchCoverage value.
	Name:  "epoch-fast-paths-consult-watch-coverage",
	Claim: "A truncated watch stops the epoch moving without reporting it, so epoch equality is trusted only after consulting repochange.Coverage or DirWatched at the grain of the claim.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/repochange", "EpochCurrent"),
		invariants.Func("internal/repochange", "CredentialEpochCurrentByKey"),
		invariants.Func("internal/repochange", "CurrentCredentialEpochByKey"),
		invariants.Func("internal/repochange", "CredentialCoverage"),
		invariants.Decl("internal/repochange", "CredentialWatchCoverage"),
	},
	Exempt: epochTrustExemptions,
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
		files := r.GoFiles(func(f *invariants.GoFile) bool {
			return invariants.Production(f) && !isDoorTestSupport(f)
		}, "internal", "cmd", "pkg", "config")
		packages := map[string]bool{repochangePkg: true}
		for _, f := range files {
			packages[f.Pkg] = true
		}
		var funcs []*epochFunc
		for _, f := range files {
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
			f.Funcs(func(fn *ast.FuncDecl) {
				funcs = append(funcs, inspectFallbackEpochFunc(r, f, repochangePkg, packages, fn))
			})
		}
		violations, credentialGoverned := checkWatchCoverageFuncs(funcs, func(key string) bool {
			return r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key})
		})
		r.Expect(credentialGoverned, "production functions that read credential-stream epochs")
		for _, v := range violations {
			r.ReportInput(invariants.InputSite{File: v.file, Key: v.key}, invariants.ID{Call: "check", Finding: "violation", Key: v.key}, "%s", v.msg)
		}
	},
}}

type watchCoverageViolation struct {
	file string
	key  string
	msg  string
}

// checkWatchCoverageFuncs checks catalog and credential epoch trust separately;
// credential exemptions carry a "#credential" key suffix. credentialGoverned
// counts the unexempted functions that read credential-stream epochs.
func checkWatchCoverageFuncs(funcs []*epochFunc, exempt func(string) bool) (violations []watchCoverageViolation, credentialGoverned int) {
	consultsCatalog, consultsCred := coverageConsultingFuncs(funcs)
	for _, fn := range funcs {
		file, _, _ := strings.Cut(fn.key, ":")
		file = "lycaon/" + file
		if fn.comparesCredEpochs && !exempt(fn.key+"#credential") {
			credentialGoverned++
			if !consultsCred[fn] {
				violations = append(violations, watchCoverageViolation{
					file: file,
					key:  fn.key + "#credential",
					msg:  fmt.Sprintf("%s trusts credential epoch equality without credential watch coverage", fn.key),
				})
			}
		}
		if fn.comparesEpochs && !exempt(fn.key) && !consultsCatalog[fn] {
			violations = append(violations, watchCoverageViolation{
				file: file,
				key:  fn.key,
				msg:  fmt.Sprintf("%s trusts epoch equality without repochange.Coverage or DirWatched", fn.key),
			})
		}
	}
	return violations, credentialGoverned
}

type epochCall struct {
	obj          *types.Func // exact type-checked callee when available
	name         string      // fallback callee name for non-host build-tagged files
	pkgPath      string      // fallback resolved package path
	selfReceiver string      // fallback receiver type name when calling through the enclosing method's own receiver ident
}

type epochFunc struct {
	key                string // repo-relative file:FuncName
	name               string // function name alone
	pkgPath            string // full import path of declaring package
	recvType           string // receiver type name for methods, "" for functions
	obj                *types.Func
	comparesEpochs     bool
	comparesCredEpochs bool
	consultsCatalog    bool
	consultsCred       bool
	calls              []epochCall
}

// classifyRepochangeCall records a repochange callee that compares or
// consults watch epochs. It reports false for every other callee.
func (out *epochFunc) classifyRepochangeCall(name string) bool {
	switch name {
	case "EpochCurrent", "EpochCurrentByKey":
		out.comparesEpochs = true
	case "CredentialEpochCurrentByKey", "CurrentCredentialEpochByKey":
		out.comparesCredEpochs = true
	case "Coverage", "DirWatched":
		out.consultsCatalog = true
	case "CredentialCoverage":
		out.consultsCred = true
	default:
		return false
	}
	return true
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
	epochVars := collectRepochangeEpochVars(info, fn.Body, repochangePkg)
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.Ident:
			// Reading a sampled credential coverage value consults it.
			if obj := info.Uses[node]; obj != nil && isRepochangeType(obj.Type(), repochangePkg, "CredentialWatchCoverage") {
				out.consultsCred = true
			}
		case *ast.BinaryExpr:
			if (node.Op == token.EQL || node.Op == token.NEQ) &&
				!isConstantEpochOperand(node.X) && !isConstantEpochOperand(node.Y) &&
				(isRepochangeEpochExpr(info, node.X, repochangePkg, epochVars) || isRepochangeEpochExpr(info, node.Y, repochangePkg, epochVars)) {
				out.comparesEpochs = true
			}
		case *ast.CallExpr:
			callee, _ := typeutil.Callee(info, node).(*types.Func)
			if callee == nil {
				return true
			}
			if callee.Pkg() != nil && callee.Pkg().Path() == repochangePkg && out.classifyRepochangeCall(callee.Name()) {
				return true
			}
			out.calls = append(out.calls, epochCall{obj: callee})
		}
		return true
	})
	return out
}

// inspectFallbackEpochFunc handles files excluded by host build constraints.
// It resolves only direct package-qualified calls, same-package functions, and
// calls through the enclosing method's own receiver identifier.
func inspectFallbackEpochFunc(r *invariants.Run, f *invariants.GoFile, repochangePkg string, packages map[string]bool, fn *ast.FuncDecl) *epochFunc {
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
			switch fun := ast.Unparen(node.Fun).(type) {
			case *ast.Ident:
				out.calls = append(out.calls, epochCall{name: fun.Name, pkgPath: f.Pkg})
			case *ast.SelectorExpr:
				id, ok := ast.Unparen(fun.X).(*ast.Ident)
				if !ok {
					return true
				}
				if recvIdent != "" && id.Name == recvIdent && out.recvType != "" {
					out.calls = append(out.calls, epochCall{name: fun.Sel.Name, pkgPath: f.Pkg, selfReceiver: out.recvType})
					return true
				}
				// Only graph members can delegate a coverage check.
				if impPath, imported := fileImportPath(f, id.Name); !imported || !packages[impPath] {
					return true
				}
				if obj, ok := r.Qualified(f, fun); ok && packages[obj.Pkg] {
					if !(obj.Pkg == repochangePkg && out.classifyRepochangeCall(obj.Name)) {
						out.calls = append(out.calls, epochCall{name: obj.Name, pkgPath: obj.Pkg})
					}
				}
			}
		}
		return true
	})
	return out
}

func fileImportPath(f *invariants.GoFile, alias string) (string, bool) {
	for _, imp := range f.Syntax().Imports {
		impPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if imp.Name != nil {
			if imp.Name.Name == alias {
				return impPath, true
			}
			continue
		}
		if path.Base(impPath) == alias {
			return impPath, true
		}
	}
	return "", false
}

// coverageConsultingFuncs propagates watch-coverage consultation only along
// resolved exact callees (type-checked *types.Func for host files, or exact
// package/self-receiver callees for non-host build-tagged files). Catalog
// coverage (Coverage/DirWatched) and credential coverage (CredentialCoverage)
// propagate separately so neither can substitute for the other.
func coverageConsultingFuncs(funcs []*epochFunc) (consultsCatalog, consultsCred map[*epochFunc]bool) {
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
	consultsCatalog = map[*epochFunc]bool{}
	consultsCred = map[*epochFunc]bool{}
	for _, fn := range funcs {
		if fn.consultsCatalog {
			consultsCatalog[fn] = true
		}
		if fn.consultsCred {
			consultsCred[fn] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for _, fn := range funcs {
			for _, call := range fn.calls {
				for _, target := range resolve(call) {
					if !consultsCatalog[fn] && consultsCatalog[target] {
						consultsCatalog[fn] = true
						changed = true
					}
					if !consultsCred[fn] && consultsCred[target] {
						consultsCred[fn] = true
						changed = true
					}
				}
			}
		}
	}
	return consultsCatalog, consultsCred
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

// collectRepochangeEpochVars tracks local variables assigned from
// repochange.Epoch (or its .Value / repochange.Event epoch fields) so extracting
// operands into locals before comparison cannot bypass watch-coverage detection.
func collectRepochangeEpochVars(info *types.Info, body *ast.BlockStmt, repochangePkg string) map[types.Object]bool {
	epochVars := map[types.Object]bool{}
	markIdent := func(expr ast.Expr) bool {
		id, ok := ast.Unparen(expr).(*ast.Ident)
		if !ok || id.Name == "_" {
			return false
		}
		obj := info.Defs[id]
		if obj == nil {
			obj = info.Uses[id]
		}
		if obj == nil || epochVars[obj] {
			return false
		}
		epochVars[obj] = true
		return true
	}
	for changed := true; changed; {
		changed = false
		ast.Inspect(body, func(n ast.Node) bool {
			switch stmt := n.(type) {
			case *ast.AssignStmt:
				for i, lhs := range stmt.Lhs {
					if i >= len(stmt.Rhs) {
						continue
					}
					if isRepochangeEpochExpr(info, stmt.Rhs[i], repochangePkg, epochVars) && markIdent(lhs) {
						changed = true
					}
				}
			case *ast.ValueSpec:
				for i, name := range stmt.Names {
					if i >= len(stmt.Values) {
						continue
					}
					if isRepochangeEpochExpr(info, stmt.Values[i], repochangePkg, epochVars) && markIdent(name) {
						changed = true
					}
				}
			}
			return true
		})
	}
	return epochVars
}

// isRepochangeEpochExpr reports whether expr evaluates to repochange.Epoch (or
// a pointer to it), accesses repochange.Epoch.Value, selects an epoch field on
// repochange.Event (WorktreeEpoch, FirstWorktreeEpoch, OpenedEpoch), or
// references a local variable derived from one. Non-repochange counters (such
// as CRDT int64 epochs or uint64 background activity counters) and struct
// literals containing a map of epochs return false.
func isRepochangeEpochExpr(info *types.Info, expr ast.Expr, repochangePkg string, epochVars map[types.Object]bool) bool {
	expr = ast.Unparen(expr)
	if isRepochangeType(info.TypeOf(expr), repochangePkg, "Epoch") {
		return true
	}
	switch node := expr.(type) {
	case *ast.Ident:
		if obj := info.Uses[node]; obj != nil && epochVars[obj] {
			return true
		}
	case *ast.SelectorExpr:
		if isRepochangeType(info.TypeOf(node.X), repochangePkg, "Epoch") && node.Sel.Name == "Value" {
			return true
		}
		if isRepochangeType(info.TypeOf(node.X), repochangePkg, "Event") &&
			strings.Contains(strings.ToLower(node.Sel.Name), "epoch") {
			return true
		}
	}
	return false
}

func isRepochangeType(t types.Type, repochangePkg, name string) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}
	return named.Obj().Pkg().Path() == repochangePkg && named.Obj().Name() == name
}

// epochTrustExemptions compare repochange watch epochs where coverage is checked
// by an injected callback, by callers, or alongside a fresh directory stat stamp.
var epochTrustExemptions = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: "internal/app/sessions/credential_index.go:nextStreamStepLocked", Reason: "compares shared-stream epochs under the root's sampled credential watch coverage; the credential watcher, not the catalog, owns coverage for credential roots"},
	{Call: "check", Finding: "violation", Key: "internal/app/sessions/credential_index_batch.go:enqueue", Reason: "deduplicates identical epoch deliveries in a pending batch; does not trust epoch equality for freshness"},
	{Call: "check", Finding: "violation", Key: "internal/app/sessions/credential_index_batch.go:discardUpTo", Reason: "discards pre-cut queued events during a fresh full scan cut; does not trust epoch equality for freshness"},
	{Call: "check", Finding: "violation", Key: "internal/app/sessions/credential_index_coverage.go:currentLocked", Reason: "compares shared-stream epochs under the root's sampled credential watch coverage; the credential watcher, not the catalog, owns coverage for credential roots"},
	{Call: "check", Finding: "violation", Key: "internal/app/sessions/credential_index_coverage.go:proofStillValidLocked", Reason: "compares shared-stream epochs under the root's resampled credential watch coverage; the credential watcher, not the catalog, owns coverage for credential roots"},
	{Call: "check", Finding: "violation", Key: "internal/app/sessions/credential_index_roots.go:containsValidProof", Reason: "matches an already-verified pendingIrrelevantProof entry within projectCurrent after post-probe coverage resampling"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/credential_epoch.go:CredentialEpochCurrentByKey", Reason: "the pre-resolved-key credential-stream primitive itself; coverage is a separate question its callers ask"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/credential_epoch.go:CredentialEpochCurrentByKey#credential", Reason: "the pre-resolved-key credential-stream primitive itself; coverage is a separate question its callers ask"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/debounce.go:NotifyOpeningResync", Reason: "records opening epoch reservation and gaps in a notification batch; cache consumers separately verify observation coverage"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/debounce.go:NotifyWorktreeChangesWithCause", Reason: "records gaps in a notification batch; cache consumers separately verify observation coverage"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/debounce.go:pendingChangesAfterByKey", Reason: "inspects active debounced generations strictly after since; callers separately verify observation coverage"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/opening_provenance.go:PureOpening", Reason: "verifies boot identity consistency on an event's opening provenance; cache consumers separately verify observation coverage"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/epoch_continuity.go:ContiguousAfter", Reason: "checks event stream continuity; consumers separately verify observation coverage"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/notify.go:EpochCurrent", Reason: "the primitive itself; coverage is a separate question its callers ask"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/notify.go:EpochCurrentByKey", Reason: "the pre-resolved-key primitive itself; coverage is a separate question its callers ask"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/refresh.go:buildRoot", Reason: "the comparison rejects a catalog build whose tree moved under it; it reuses nothing, and any consumer of the stamped generation is the one that must trust it"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/directory_collection.go:collectDirectoryObservation", Reason: "reuses a listing only when the directory's fresh stat stamp also matches, which holds whether or not a watch covered the directory"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog/store_core.go:settleEpoch", Reason: "records the epoch a completed pass observed and queues known concurrent changes; openStore owns reuse and consults coverage with a bounded validation age"},
}
