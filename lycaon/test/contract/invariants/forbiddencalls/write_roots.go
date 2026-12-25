package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"path"
	"regexp"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const engineMain = "cmd/lycaon"

func checkWriteRoots(r *invariants.Run) {
	var roots []structField
	for _, typ := range []string{"Confinement", "Request"} {
		for _, name := range []string{"Roots", "GrantedWriteRoots"} {
			roots = append(roots, fieldOf(r, "internal/confine", typ, name))
		}
	}
	pkgs := enginePackages(r)
	findOrigins(pkgs, roots, isAbsolutePath, func(o valueOrigin) {
		reportFixedRoot(r, o.file, o.pos, o.reaches, o.through)
	})
	// Another platform's files have no types, so only what they give a root
	// directly is read.
	fieldWrites(r, roots, func(w fieldWrite) {
		if w.pkg == nil && w.value != nil && literalPath(w.value) {
			reportFixedRoot(r, w.file, w.pos, w.field, w.field.name)
		}
	})
}

func reportFixedRoot(r *invariants.Run, file *invariants.GoFile, pos token.Pos, root structField, through string) {
	r.ReportAt(pos, file.Site(pos), "a path fixed in source reaches %s.%s through %s; take roots from tools.ConfineRootsForAction or a reviewed grant", root.typ, root.name, through)
}

// enginePackages returns this module's packages that the engine is built from.
// Helpers that only tests import run in no session.
func enginePackages(r *invariants.Run) []*invariants.TypedPackage {
	built := map[*types.Package]bool{}
	var visit func(*types.Package)
	visit = func(pkg *types.Package) {
		if !built[pkg] {
			built[pkg] = true
			for _, dep := range pkg.Imports() {
				visit(dep)
			}
		}
	}
	visit(r.TypedPackage(engineMain).Types)
	return slices.DeleteFunc(slices.Clone(r.TypedPackages(invariants.Source...)), func(pkg *invariants.TypedPackage) bool {
		return !built[pkg.Types]
	})
}

var absolutePath = regexp.MustCompile(`^(/|~|[A-Za-z]:[/\\])`)

// isAbsolutePath ignores relative paths: a confinement refuses them as roots,
// and behind another path they only name what is below it.
func isAbsolutePath(text string) bool { return absolutePath.MatchString(text) }

// Library calls whose result holds paths of their arguments.
var (
	pathListCalls = map[string]bool{
		"append": true, "cmp.Or": true,
		"slices.Clip": true, "slices.Clone": true, "slices.Collect": true, "slices.Compact": true, "slices.Concat": true,
		"slices.Grow": true, "slices.Insert": true, "slices.Sorted": true, "slices.Values": true,
	}
	// The result begins with the first argument that is not empty.
	pathPrefixCalls = map[string]bool{
		"filepath.Abs": true, "filepath.Clean": true, "filepath.Dir": true, "filepath.EvalSymlinks": true, "filepath.FromSlash": true,
		"filepath.Join": true, "filepath.ToSlash": true, "path.Clean": true, "path.Dir": true, "path.Join": true,
		"strings.Clone": true, "strings.Split": true, "strings.TrimRight": true, "strings.TrimSpace": true, "strings.TrimSuffix": true,
	}
)

// pathPart is one expression that a path or list of paths is made from. keys
// selects the keys of a map instead of its entries.
type pathPart struct {
	expr ast.Expr
	keys bool
}

// pathParts returns what a path or list of paths is made from. A path counts
// as fixed where its beginning is. known is false for a call that computes its
// result. info is nil in a file without types.
func pathParts(info *types.Info, whole pathPart) (parts []pathPart, known bool) {
	from := func(exprs ...ast.Expr) []pathPart {
		for _, expr := range exprs {
			parts = append(parts, pathPart{expr, whole.keys})
		}
		return parts
	}
	switch e := whole.expr.(type) {
	case *ast.StarExpr:
		return from(e.X), true
	case *ast.UnaryExpr:
		return from(e.X), true
	case *ast.SliceExpr:
		return from(e.X), true
	case *ast.IndexExpr:
		return from(e.X), true
	case *ast.TypeAssertExpr:
		return from(e.X), true
	case *ast.BinaryExpr:
		return from(e.X), true
	case *ast.CompositeLit:
		return literalParts(info, e, whole.keys), true
	case *ast.CallExpr:
		if info != nil && info.Types[e.Fun].IsType() {
			return from(e.Args...), true
		}
		switch name := calleeName(info, e); {
		case name == "maps.Keys" || name == "maps.Values":
			return []pathPart{{e.Args[0], name == "maps.Keys"}}, true
		case pathListCalls[name]:
			return from(e.Args...), true
		case pathPrefixCalls[name]:
			for _, arg := range e.Args {
				if info == nil || info.Types[arg].Value == nil || constant.StringVal(info.Types[arg].Value) != "" {
					return from(arg), true
				}
			}
			return nil, true
		}
	}
	return nil, false
}

// literalParts returns the elements of a list, or the keys or entries of a
// map. The fields of a struct are followed on their own.
func literalParts(info *types.Info, lit *ast.CompositeLit, keys bool) []pathPart {
	if info != nil {
		if _, ok := pointee(info.TypeOf(lit)).Underlying().(*types.Struct); ok {
			return nil
		}
	}
	var parts []pathPart
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			elt = kv.Value
			if keys && info != nil && isMap(info.TypeOf(lit)) {
				parts = append(parts, pathPart{expr: kv.Key})
				continue
			}
		}
		parts = append(parts, pathPart{elt, keys})
	}
	return parts
}

// calleeName returns "package.Function" for a library function, or the name of
// a builtin.
func calleeName(info *types.Info, call *ast.CallExpr) string {
	if info != nil {
		if fn := calledFunc(info, call); fn != nil {
			return path.Base(fn.FullName())
		}
	}
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		if info != nil {
			if _, builtin := info.Uses[fun].(*types.Builtin); !builtin {
				return ""
			}
		}
		return fun.Name
	case *ast.SelectorExpr:
		if pkg, ok := fun.X.(*ast.Ident); ok && info == nil {
			return pkg.Name + "." + fun.Sel.Name
		}
	}
	return ""
}

// literalPath reports whether a path in expr begins with a literal.
func literalPath(expr ast.Expr) bool {
	expr = ast.Unparen(expr)
	if text, ok := invariants.LiteralString(expr); ok {
		return isAbsolutePath(text)
	}
	parts, _ := pathParts(nil, pathPart{expr: expr})
	for _, part := range parts {
		if literalPath(part.expr) {
			return true
		}
	}
	return false
}
