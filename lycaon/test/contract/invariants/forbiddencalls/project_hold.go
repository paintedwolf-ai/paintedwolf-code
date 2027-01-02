package forbiddencalls

import (
	"go/ast"
	"go/types"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	apiPkg          = "github.com/lycaon/lycaon/internal/api"
	requestScopePkg = "github.com/lycaon/lycaon/internal/api/requestscope"
	fseffectPkg     = "github.com/lycaon/lycaon/internal/fseffect"
	projectPkg      = "github.com/lycaon/lycaon/internal/project"
)

var projectHoldRules = []invariants.Invariant{{
	// Not seen: writes reached only through an interface or a stored function value,
	// or writes performed asynchronously in a spawned goroutine.
	Name:  "project-writing-routes-hold-the-project",
	Claim: "Every v1 project or session route that reaches durable file writes or repository changes by name holds the project.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/api", "Server.holdProject"),
		invariants.Decl("internal/api", "Server.holdChatProject"),
		invariants.Decl("internal/api/requestscope", "BeginRuntime"),
		invariants.Decl("internal/fseffect", "Replace"),
		invariants.Decl("internal/gitexec", "Change"),
	},
	Exemptions: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "operationDeleteSession", Reason: "session deletion coordinates project lifecycle inside the session deletion owner"},
		{Call: "check", Finding: "violation", Key: "operationSendPrompt", Reason: "admitted turns hold the project in the turn runner rather than during HTTP submission"},
		{Call: "check", Finding: "violation", Key: "operationCancelProjectPromotion", Reason: "canceling a promotion takes the exclusive project mutation gate inside the promotion engine"},
		{Call: "check", Finding: "violation", Key: "operationInvokeProjectCommand", Reason: "reaches MCP provider calls rather than direct project file writes"},
		{Call: "check", Finding: "violation", Key: "operationInvokeSessionCommand", Reason: "reaches MCP provider calls rather than direct project file writes"},
		{Call: "check", Finding: "violation", Key: "operationResolveContributionChoices", Reason: "reaches MCP provider calls rather than direct project file writes"},
		{Call: "check", Finding: "violation", Key: "operationSearchContributionSource", Reason: "reaches MCP provider calls rather than direct project file writes"},
	},
	Check: func(r *invariants.Run) {
		bodies := collectNamedCalls(r, "internal")
		writes := map[*types.Func]bool{}
		holders := map[*types.Func]bool{}
		for _, body := range bodies {
			for _, call := range body.calls {
				if isProjectWriteCall(call.fn) {
					writes[call.fn] = true
				}
				if isProjectHoldCall(call.fn) {
					holders[call.fn] = true
				}
			}
		}
		bodies.spreadCalls(writes, func(*types.Func) bool { return true }, func(c namedCall) bool { return !c.later })
		bodies.spreadCalls(holders, func(*types.Func) bool { return true }, func(c namedCall) bool { return !c.later })

		pkg := r.TypedPackage("internal/api")
		if pkg == nil {
			return
		}
		opPaths := operationPaths(pkg)
		checked := 0
		for i := range pkg.Files {
			ast.Inspect(pkg.Syntax()[i], func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 3 || !isRegisterV1Operation(pkg.Info, call.Fun) {
					return true
				}
				opIdent, ok := call.Args[1].(*ast.Ident)
				if !ok {
					return true
				}
				opPath := opPaths[pkg.Info.Uses[opIdent]]
				if !isProjectOrSessionPath(opPath) {
					return true
				}
				checked++
				if wrappedWithHold(pkg.Info, call.Args[2]) {
					return true
				}
				handler := unwrapHandlerFunc(pkg.Info, call.Args[2])
				if handler == nil || !writes[handler] || holders[handler] {
					return true
				}
				r.ReportAt(call.Args[2].Pos(), invariants.ID{Call: "check", Finding: "violation", Key: opIdent.Name},
					"route %s (%s) reaches file or repository writes via %s without holding the project (wrap in s.holdProject / s.holdChatProject or call requestscope.BeginRuntime)",
					opIdent.Name, opPath, handler.FullName())
				return true
			})
		}
		r.Expect(checked, "registered project or session v1 routes")
	},
}}

func isProjectWriteCall(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	switch fn.Pkg().Path() {
	case fseffectPkg:
		switch fn.Name() {
		case "Replace", "CreateExclusive", "Remove", "RenameNoReplace":
			return true
		}
	case gitexecPkg:
		return fn.Name() == "Change"
	}
	return false
}

func isProjectHoldCall(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	switch fn.Pkg().Path() {
	case requestScopePkg:
		return fn.Name() == "BeginRuntime"
	case projectPkg:
		return fn.Name() == "BeginRuntime" || fn.Name() == "BeginMutation"
	}
	return false
}

func isProjectOrSessionPath(p string) bool {
	return strings.HasPrefix(p, "/v1/projects/{id}/") || p == "/v1/projects/{id}" ||
		strings.HasPrefix(p, "/v1/sessions/{id}/") || p == "/v1/sessions/{id}"
}

func isRegisterV1Operation(info *types.Info, expr ast.Expr) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "registerV1Operation" {
		return false
	}
	fn, ok := info.Uses[sel.Sel].(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == apiPkg
}

func wrappedWithHold(info *types.Info, expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	fn, ok := info.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != apiPkg {
		return false
	}
	return fn.Name() == "holdProject" || fn.Name() == "holdChatProject"
}

func unwrapHandlerFunc(info *types.Info, expr ast.Expr) *types.Func {
	for {
		switch node := expr.(type) {
		case *ast.CallExpr:
			if len(node.Args) == 0 {
				return nil
			}
			expr = node.Args[len(node.Args)-1]
		case *ast.SelectorExpr:
			if fn, ok := info.Uses[node.Sel].(*types.Func); ok {
				return fn.Origin()
			}
			return nil
		case *ast.Ident:
			if fn, ok := info.Uses[node].(*types.Func); ok {
				return fn.Origin()
			}
			return nil
		default:
			return nil
		}
	}
}

func operationPaths(pkg *invariants.TypedPackage) map[types.Object]string {
	out := map[types.Object]string{}
	for _, syntax := range pkg.Syntax() {
		for _, decl := range syntax.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					lit, ok := vs.Values[i].(*ast.CompositeLit)
					if !ok {
						continue
					}
					for _, elt := range lit.Elts {
						kv, ok := elt.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						key, ok := kv.Key.(*ast.Ident)
						if !ok || key.Name != "Path" {
							continue
						}
						val, ok := kv.Value.(*ast.BasicLit)
						if !ok {
							continue
						}
						if unquoted, err := strconv.Unquote(val.Value); err == nil {
							if obj := pkg.Info.Defs[name]; obj != nil {
								out[obj] = unquoted
							}
						}
					}
				}
			}
		}
	}
	return out
}
