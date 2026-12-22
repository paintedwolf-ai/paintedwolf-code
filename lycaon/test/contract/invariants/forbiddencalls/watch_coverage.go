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
			imports := fallbackImports(f)
			f.Funcs(func(fn *ast.FuncDecl) { funcs = append(funcs, inspectFallbackEpochFunc(f, imports, repochangePkg, fn)) })
		}
		consults := coverageConsultingFuncs(funcs)
		for _, fn := range funcs {
			if fn.comparesEpochs && !r.Exempt(fn.key) && !consults[fn] {
				r.Report("%s trusts epoch equality without repochange.Coverage or DirWatched", fn.key)
			}
		}
	},
}}

// Repochange calls that read an epoch, and those that consult watch coverage.
var (
	epochReads    = map[string]bool{"EpochCurrent": true, "TryEpochSnapshot": true}
	coverageReads = map[string]bool{"Coverage": true, "TryCoverage": true, "DirWatched": true}
)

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
	epochVars := collectRepochangeEpochVars(info, fn.Body, repochangePkg)
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if (node.Op == token.EQL || node.Op == token.NEQ) &&
				!isConstantEpochOperand(node.X) && !isConstantEpochOperand(node.Y) &&
				(isRepochangeEpochExpr(info, node.X, repochangePkg, epochVars) || isRepochangeEpochExpr(info, node.Y, repochangePkg, epochVars)) {
				out.comparesEpochs = true
			}
		case *ast.CallExpr:
			callee := resolveTypedCallee(info, node.Fun)
			if callee == nil {
				return true
			}
			if callee.Pkg() != nil && callee.Pkg().Path() == repochangePkg {
				switch {
				case epochReads[callee.Name()]:
					out.comparesEpochs = true
					return true
				case coverageReads[callee.Name()]:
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

func fallbackImports(f *invariants.GoFile) map[string]string {
	imports := map[string]string{}
	for _, spec := range f.Syntax().Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		var name string
		if spec.Name != nil {
			name = spec.Name.Name
			if name == "_" || name == "." {
				continue
			}
		} else {
			name = path.Base(importPath)
		}
		imports[name] = importPath
	}
	return imports
}

// inspectFallbackEpochFunc handles files excluded by host build constraints.
// It resolves only direct package-qualified calls, same-package functions, and
// calls through the enclosing method's own receiver identifier.
func inspectFallbackEpochFunc(f *invariants.GoFile, imports map[string]string, repochangePkg string, fn *ast.FuncDecl) *epochFunc {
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
			if sel, ok := ast.Unparen(node.Fun).(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok {
					if pkgPath, ok := imports[id.Name]; ok {
						selName := sel.Sel.Name
						switch {
						case pkgPath == repochangePkg && epochReads[selName]:
							out.comparesEpochs = true
						case pkgPath == repochangePkg && coverageReads[selName]:
							out.consults = true
						case selName != "":
							out.calls = append(out.calls, epochCall{name: selName, pkgPath: pkgPath})
						}
						return true
					}
				}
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
	{Key: "internal/app/sessions/credential_index.go:current", Reason: "consults repochange.Coverage through the index's injected coverage func"},
	{Key: "internal/app/sessions/credential_index.go:next", Reason: "consults repochange.Coverage through the index's injected coverage func"},
	{Key: "internal/repochange/debounce.go:NotifyWorktreeChanges", Reason: "records gaps in a notification batch; cache consumers separately verify observation coverage"},
	{Key: "internal/repochange/epoch_continuity.go:ContiguousAfter", Reason: "checks event stream continuity; consumers separately verify observation coverage"},
	{Key: "internal/repochange/notify.go:EpochCurrent", Reason: "the primitive itself; coverage is a separate question its callers ask"},
	{Key: "internal/sourcecatalog/refresh.go:buildRoot", Reason: "the comparison rejects a catalog build whose tree moved under it; it reuses nothing, and any consumer of the stamped generation is the one that must trust it"},
	{Key: "internal/sourcecatalog/directory_collection.go:collectDirectoryObservation", Reason: "reuses a listing only when the directory's fresh stat stamp also matches, which holds whether or not a watch covered the directory"},
	{Key: "internal/sourcecatalog/store_core.go:settleEpoch", Reason: "records the epoch a completed pass observed and queues known concurrent changes; openStore owns reuse and consults coverage with a bounded validation age"},
}
