package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

var recordWriteEffects = []invariants.Invariant{{
	Name: "record-write-services-stay-within-effect-class",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/recordrelations", "All"),
	},
	Check: checkRecordWriteServiceEffects,
}}

func checkRecordWriteServiceEffects(r *invariants.Run) {
	prog := r.Types()
	checked := 0
	for _, rel := range recordrelations.All() {
		if rel.Write == nil {
			continue
		}
		checked++
		CheckServiceEffectClass(r, prog, string(rel.Name), rel.Write.Service, rel.Write.Effect)
	}
	r.Expect(checked, "writable record relations checked for effect-class confinement")
}

// CheckServiceEffectClass verifies that the type-checked call graph rooted at
// service reaches no side-effect sink outside effect.
func CheckServiceEffectClass(
	r *invariants.Run,
	prog *invariants.Program,
	relName string,
	service string,
	effect recordrelations.EffectClass,
) {
	rootFn, ok := resolveQualifiedFunc(prog, service)
	if !ok {
		r.Report("record relation %s declares write service %q, which was not found in the type-checked program", relName, service)
		return
	}
	funcBodies := indexFuncDecls(prog)
	visited := map[*types.Func]bool{}
	var walk func(fn *types.Func, chain []string)
	walk = func(fn *types.Func, chain []string) {
		if fn == nil || visited[fn] {
			return
		}
		visited[fn] = true
		decl, hasBody := funcBodies[fn]
		if !hasBody || decl.body == nil {
			return
		}
		ast.Inspect(decl.body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			callee := resolvedCallee(decl.pkg.Info, call.Fun)
			if callee == nil {
				return true
			}
			if sinkClass, isSink := classifyEffectSink(prog, callee); isSink && !effectAllowsSink(effect, sinkClass) {
				r.ReportAt(call.Pos(), "record write service %s (relation %s, effect %s) reaches %s sink %s via %s",
					service, relName, effect, sinkClass, formatFunc(callee), strings.Join(chain, " -> "))
				return true
			}
			if callee.Pkg() != nil && strings.HasPrefix(callee.Pkg().Path(), r.Go().Module+"/") {
				walk(callee, append(chain, formatFunc(callee)))
			}
			return true
		})
	}
	walk(rootFn, []string{formatFunc(rootFn)})
}

type funcDeclInfo struct {
	pkg  *invariants.TypedPackage
	body *ast.BlockStmt
}

func indexFuncDecls(prog *invariants.Program) map[*types.Func]funcDeclInfo {
	out := map[*types.Func]funcDeclInfo{}
	for _, path := range prog.Order {
		pkg := prog.Packages[path]
		for _, f := range pkg.Syntax() {
			for _, d := range f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Name == nil {
					continue
				}
				if obj, ok := pkg.Info.Defs[fd.Name].(*types.Func); ok && obj != nil {
					out[obj] = funcDeclInfo{pkg: pkg, body: fd.Body}
				}
			}
		}
	}
	return out
}

// resolveQualifiedFunc resolves "pkg/path.Func" or "pkg/path.(*Type).Method" or
// "pkg/path.Type.Method" against prog.
func resolveQualifiedFunc(prog *invariants.Program, qualified string) (*types.Func, bool) {
	// Split package path from symbol at the first '.' after the last '/'.
	slash := strings.LastIndex(qualified, "/")
	dot := strings.Index(qualified[slash+1:], ".")
	if dot < 0 {
		return nil, false
	}
	dot += slash + 1
	pkgPath := qualified[:dot]
	sym := qualified[dot+1:]
	tp, ok := prog.Packages[pkgPath]
	if !ok || tp == nil || tp.Types == nil {
		return nil, false
	}
	scope := tp.Types.Scope()
	if !strings.Contains(sym, ".") {
		fn, ok := scope.Lookup(sym).(*types.Func)
		return fn, ok && fn != nil
	}
	recvRaw, methodName, ok := strings.Cut(sym, ".")
	if !ok {
		return nil, false
	}
	recvName := strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(recvRaw, "("), ")"), "*")
	tn, ok := scope.Lookup(recvName).(*types.TypeName)
	if !ok || tn == nil {
		return nil, false
	}
	named, ok := tn.Type().(*types.Named)
	if !ok {
		return nil, false
	}
	for i := range named.NumMethods() {
		m := named.Method(i)
		if m.Name() == methodName {
			return m, true
		}
	}
	return nil, false
}

func resolvedCallee(info *types.Info, expr ast.Expr) *types.Func {
	switch e := expr.(type) {
	case *ast.Ident:
		if fn, ok := info.Uses[e].(*types.Func); ok {
			return fn
		}
	case *ast.SelectorExpr:
		if sel, ok := info.Selections[e]; ok {
			if fn, ok := sel.Obj().(*types.Func); ok {
				return fn
			}
		}
		if fn, ok := info.Uses[e.Sel].(*types.Func); ok {
			return fn
		}
	case *ast.IndexExpr:
		return resolvedCallee(info, e.X)
	case *ast.IndexListExpr:
		return resolvedCallee(info, e.X)
	}
	return nil
}

func classifyEffectSink(_ *invariants.Program, fn *types.Func) (recordrelations.EffectClass, bool) {
	if fn == nil || fn.Pkg() == nil {
		return "", false
	}
	pkg := fn.Pkg().Path()
	name := fn.Name()

	// Workspace write sinks
	if pkg == "os" {
		switch name {
		case "WriteFile", "Rename", "Remove", "RemoveAll", "Mkdir", "MkdirAll", "Create", "OpenFile", "Symlink", "Link", "Chmod", "Chown":
			return recordrelations.EffectWorkspace, true
		}
	}
	if strings.HasSuffix(pkg, "/internal/fseffect") {
		switch name {
		case "Replace", "WriteFile", "Remove", "RemoveAll", "MkdirAll":
			return recordrelations.EffectWorkspace, true
		}
	}

	// Egress sinks
	if pkg == "net/http" || strings.HasSuffix(pkg, "/internal/httpaction") {
		return recordrelations.EffectEgress, true
	}
	if pkg == "net" && strings.HasPrefix(name, "Dial") {
		return recordrelations.EffectEgress, true
	}

	// Credential sinks
	if strings.HasSuffix(pkg, "/internal/secretcap") || strings.Contains(pkg, "/internal/secretcap/") ||
		strings.HasSuffix(pkg, "/internal/secrets") || strings.Contains(pkg, "/internal/secrets/") {
		return recordrelations.EffectCredential, true
	}

	return "", false
}

func effectAllowsSink(declared, sink recordrelations.EffectClass) bool {
	return declared == sink
}

func formatFunc(fn *types.Func) string {
	if fn == nil {
		return "<nil>"
	}
	if fn.Pkg() == nil {
		return fn.Name()
	}
	if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
		return fn.Pkg().Path() + ".(" + types.TypeString(sig.Recv().Type(), func(p *types.Package) string { return "" }) + ")." + fn.Name()
	}
	return fn.Pkg().Path() + "." + fn.Name()
}

var _ = token.NoPos
