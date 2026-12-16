package vocabsets

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

func extractGoSets(r *invariants.Run) []LiteralSet {
	files := r.GoFiles(invariants.Production, invariants.Source...)
	r.Expect(len(files), "production Go files")
	fset := r.Go().Fset
	var out []LiteralSet
	prog := r.Types()
	vocabs := r.Vocabularies()
	owners := untypedConstantOwners(r, vocabs)
	for _, f := range files {
		rel := "lycaon/" + f.Rel
		file := f.Syntax()
		if isGeneratedPath(rel) || ast.IsGenerated(file) {
			continue
		}
		var info *types.Info
		if pkg := prog.Packages[f.Pkg]; pkg != nil {
			info = pkg.Info
		}
		ast.PreorderStack(file, nil, func(n ast.Node, parents []ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || len(lit.Elts) < 2 {
				return true
			}
			shape, raw, ok := goCompositeStringMembers(lit, info)
			if !ok {
				return true
			}
			members := invariants.SortedMembers(raw)
			if len(members) < 2 {
				return true
			}
			out = append(out, LiteralSet{
				File:       rel,
				Location:   goUse(info, lit, parents),
				TableValue: goTableValue(info, lit, r.Go().Module),
				Domain:     goDomain(info, lit, vocabs, r.Go().Module, owners),
				Exhaustive: goValueProjection(info, lit),
				NonSet:     goNonSet(info, lit, parents, r.Go().Module),
				Line:       fset.Position(lit.Pos()).Line,
				Lang:       "go",
				Shape:      shape,
				Members:    members,
			})
			return true
		})
	}
	return out
}

// Identify direct package tables separately from local declarations and
// assignments. An unrelated use in the same file must remain visible.
func goUse(info *types.Info, lit *ast.CompositeLit, parents []ast.Node) string {
	var scope, name string
	var fields []string
	for _, node := range parents {
		switch p := node.(type) {
		case *ast.FuncDecl:
			scope = p.Name.Name
			if p.Recv != nil && len(p.Recv.List) == 1 {
				scope = types.ExprString(p.Recv.List[0].Type) + "." + scope
			}
		case *ast.ValueSpec:
			if len(p.Names) == 1 && len(p.Values) == 1 {
				name = p.Names[0].Name
			}
		case *ast.KeyValueExpr:
			if name != "" && p.Value != nil {
				fields = append(fields, types.ExprString(p.Key))
			}
		case *ast.AssignStmt:
			if len(p.Lhs) == 1 && len(p.Rhs) == 1 && p.Rhs[0] == lit {
				name = types.ExprString(p.Lhs[0])
			}
		}
	}
	// Keep fields of separately appended records distinct from a returned
	// map in the same function, even when they have overlapping keys.
	if info != nil && len(parents) > 0 {
		if call, ok := parents[len(parents)-1].(*ast.CallExpr); ok && len(call.Args) >= 2 && call.Args[0] != lit {
			if id, ok := call.Fun.(*ast.Ident); ok && info.Uses[id] == types.Universe.Lookup("append") {
				return scope + "/append(" + types.ExprString(call.Args[0]) + ")"
			}
		}
	}
	if name == "" {
		return scope
	}
	return strings.Join(append([]string{scope + "=" + name}, fields...), "/")
}

func goDomain(info *types.Info, lit *ast.CompositeLit, vocabs *invariants.VocabIndex, module string, owners map[*types.Const]string) string {
	if info == nil || info.TypeOf(lit) == nil {
		return ""
	}
	var key types.Type
	switch t := info.TypeOf(lit).Underlying().(type) {
	case *types.Slice:
		key = t.Elem()
	case *types.Array:
		key = t.Elem()
	case *types.Map:
		key = t.Key()
		if types.Identical(key, types.Typ[types.String]) {
			return generatedKeyDomain(info, lit, owners)
		}
	default:
		return ""
	}
	named, ok := types.Unalias(key).(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return ""
	}
	name := named.Obj().Name()
	if v, ok := vocabs.ByName(name); ok && named.Obj().Pkg().Path() == module+"/"+v.GoPackage {
		return name
	}
	return ""
}

// A keyed value table can project a whole declared domain. Membership
// maps and empty markers remain selections. completeProjection separately
// requires the resolved key type and equality with all declared members.
func goValueProjection(info *types.Info, lit *ast.CompositeLit) bool {
	if info == nil || info.TypeOf(lit) == nil {
		return false
	}
	m, ok := info.TypeOf(lit).Underlying().(*types.Map)
	if !ok {
		return false
	}
	switch elem := m.Elem().Underlying().(type) {
	case *types.Basic:
		return elem.Kind() != types.Invalid && elem.Kind() != types.Bool
	case *types.Struct:
		return elem.NumFields() > 0
	case *types.Signature:
		return true
	case *types.Slice:
		// A keyed projection of caller-supplied ranges is a table of data.
		// Empty literal slices or nil markers are still potential sets.
		for _, entry := range lit.Elts {
			kv, ok := entry.(*ast.KeyValueExpr)
			if !ok {
				return false
			}
			id, ok := kv.Value.(*ast.Ident)
			if !ok {
				return false
			}
			if _, ok := info.Uses[id].(*types.Var); !ok {
				return false
			}
		}
		return true
	}
	return false
}

// Only direct arguments can prove a value is a payload or positional argv.
// A variable, wrapper, or nested literal can still form a membership table.
func goNonSet(info *types.Info, lit *ast.CompositeLit, parents []ast.Node, module string) string {
	if info == nil {
		return ""
	}
	if schemaRecord(info, lit, parents, module) {
		return "direct JSON schema record"
	}
	// A directly initialized diagnostic payload is a record. Errors carry
	// concrete values in Data, whereas the keys of dispatch tables and
	// validation maps participate in membership decisions.
	if len(parents) > 1 {
		kv, field := parents[len(parents)-1].(*ast.KeyValueExpr)
		outer, composite := parents[len(parents)-2].(*ast.CompositeLit)
		if field && composite && kv.Value == lit {
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "Data" {
				if named, ok := info.TypeOf(outer).(*types.Named); ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == module+"/internal/toolrejection" && named.Obj().Name() == "ToolReject" {
					return "tool rejection payload"
				}
			}
		}
	}
	var arg ast.Expr = lit
	for i := len(parents) - 1; i >= 0; i-- {
		call, ok := parents[i].(*ast.CallExpr)
		if !ok {
			return ""
		}
		if id, ok := call.Fun.(*ast.Ident); ok && info.Uses[id] == types.Universe.Lookup("append") && len(call.Args) > 0 && call.Args[0] == arg {
			arg = call
			continue
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return ""
		}
		fn, ok := info.Uses[sel.Sel].(*types.Func)
		if !ok || fn.Pkg() == nil {
			return ""
		}
		if arg == lit && directGoRecord(info, lit, module, call, sel, fn) {
			return "diagnostic or response record"
		}
		switch fn.Pkg().Path() {
		case module + "/internal/gitexec":
			if strings.HasPrefix(fn.Name(), "Run") && len(call.Args) > 2 && call.Args[2] == arg {
				return "git argv"
			}
		case "os/exec":
			if (fn.Name() == "Command" || fn.Name() == "CommandContext") && call.Ellipsis.IsValid() && call.Args[len(call.Args)-1] == arg {
				return "process argv"
			}
		}
		return ""
	}
	return ""
}

func directGoRecord(info *types.Info, lit *ast.CompositeLit, module string, call *ast.CallExpr, sel *ast.SelectorExpr, fn *types.Func) bool {
	t := info.TypeOf(lit)
	if t == nil {
		return false
	}
	if _, ok := t.Underlying().(*types.Map); !ok {
		return false
	}
	// Method expressions carry an explicit receiver, shifting every argument.
	sig := fn.Signature()
	if sig.Recv() != nil {
		selection := info.Selections[sel]
		if selection == nil || selection.Kind() != types.MethodVal {
			return false
		}
		recv := types.Unalias(sig.Recv().Type())
		if ptr, ok := recv.(*types.Pointer); ok {
			recv = types.Unalias(ptr.Elem())
		}
		named, ok := recv.(*types.Named)
		if !ok || named.Obj().Pkg() != fn.Pkg() {
			return false
		}
		switch fn.Pkg().Path() + "." + named.Obj().Name() + "." + fn.Name() {
		case module + "/internal/guidance.ToolResultFacts.WithFeedback":
			return len(call.Args) == 3 && call.Args[1] == lit
		case module + "/internal/api/httpio.Responder.FailDetails":
			return len(call.Args) == 4 && call.Args[2] == lit
		}
		return false
	}
	switch fn.Pkg().Path() + "." + fn.Name() {
	case module + "/internal/api/httpio.WriteJSON":
		return len(call.Args) == 3 && call.Args[2] == lit
	case module + "/internal/toolrejection.RejectInvalidArguments", module + "/internal/browserengine.Reject", module + "/internal/tools/safecmd.Reject":
		return len(call.Args) == 2 && call.Args[1] == lit
	}
	return false
}

func goCompositeStringMembers(lit *ast.CompositeLit, info *types.Info) (string, []string, bool) {
	_, isKV := lit.Elts[0].(*ast.KeyValueExpr)
	raw := make([]string, 0, len(lit.Elts))
	for _, elt := range lit.Elts {
		if isKV {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				return "", nil, false
			}
			s, ok := goStringLiteral(kv.Key, info)
			if !ok {
				return "", nil, false
			}
			raw = append(raw, s)
			continue
		}
		if _, kv := elt.(*ast.KeyValueExpr); kv {
			return "", nil, false
		}
		s, ok := goStringLiteral(elt, info)
		if !ok {
			return "", nil, false
		}
		raw = append(raw, s)
	}
	if isKV {
		return "map", raw, true
	}
	return "slice", raw, true
}

func goStringLiteral(expr ast.Expr, info *types.Info) (string, bool) {
	if info != nil {
		if val := info.Types[expr].Value; val != nil && val.Kind() == constant.String {
			return constant.StringVal(val), true
		}
	}
	basic, ok := expr.(*ast.BasicLit)
	if !ok || basic.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(basic.Value)
	if err != nil {
		return "", false
	}
	return s, true
}
