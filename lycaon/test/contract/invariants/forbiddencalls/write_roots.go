package forbiddencalls

import (
	"go/ast"
	"go/build/constraint"
	"go/constant"
	"go/token"
	"go/types"
	"path"
	"regexp"
	"slices"
	"strings"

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
		if w.pkg == nil && w.value != nil && literalPath(w.file, w.value) {
			reportFixedRoot(r, w.file, w.pos, w.field, w.field.name)
		}
	})
}

func reportFixedRoot(r *invariants.Run, file *invariants.GoFile, pos token.Pos, root structField, through string) {
	r.ReportAt(pos, platformSite(file, pos), "a path fixed in source reaches %s.%s through %s; take roots from tools.ConfineRootsForAction or a reviewed grant", root.typ, root.name, through)
}

// platformSite names a function that each platform declares in a file of its own
// by its package, so that one exemption covers it on all of them.
func platformSite(file *invariants.GoFile, pos token.Pos) string {
	site := file.Site(pos)
	for _, group := range file.Syntax().Comments {
		if group.Pos() < file.Syntax().Package && constraint.IsGoBuild(group.List[0].Text) {
			return file.Dir + strings.TrimPrefix(site, file.Rel)
		}
	}
	return site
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

// The text that these library calls return does not begin with an argument.
var computedText = map[string]bool{
	"filepath.Base": true, "filepath.Ext": true, "filepath.Rel": true, "path.Base": true, "path.Ext": true, "os.Readlink": true,
}

// pathPart is one expression that a path or list of paths is made from. keys
// selects the keys of a map instead of its entries.
type pathPart struct {
	expr ast.Expr
	keys bool
}

// pathParts returns what a path or list of paths is made from. A path counts
// as fixed where its beginning is. known is false for a call that computes its
// result. info is nil in a file without types.
func pathParts(info *types.Info, file *invariants.GoFile, whole pathPart) (parts []pathPart, known bool) {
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
		if exprs, keys, library := libraryParts(info, file, e); library {
			whole.keys = whole.keys || keys
			return from(exprs...), true
		}
	}
	return nil, false
}

// libraryParts returns the arguments that a call outside this module puts into
// its result: every one of a list, else the first that is not empty, because a
// text begins with it. keys selects the keys of a map among them.
func libraryParts(info *types.Info, file *invariants.GoFile, call *ast.CallExpr) (exprs []ast.Expr, keys, library bool) {
	name := calleeName(info, call)
	if info != nil {
		if fn := calledFunc(info, call); fn != nil && inModule(fn) || fn == nil && name == "" {
			return nil, false, false
		}
		if from := receiverOf(info, call); from != nil {
			exprs = append(exprs, from)
		}
	}
	pkg, _, qualified := strings.Cut(name, ".")
	if info == nil && qualified && !importsLibrary(file, pkg) {
		return nil, false, false
	}
	if computedText[name] {
		return nil, false, true
	}
	switch pkg {
	case "append", "min", "max", "cmp", "maps", "slices":
		return call.Args, name == "maps.Keys", true
	}
	if !qualified {
		return nil, false, false
	}
	for _, arg := range call.Args {
		if info == nil {
			return append(exprs, arg), false, true
		}
		if value := info.Types[arg].Value; value != nil && value.Kind() == constant.String {
			if text := constant.StringVal(value); text == "" || text[0] == '%' {
				continue
			}
		}
		if holdsText(info.TypeOf(arg), map[types.Type]bool{}) {
			return append(exprs, arg), false, true
		}
	}
	return exprs, false, true
}

// importsLibrary reports whether name is a package outside this module in file.
func importsLibrary(file *invariants.GoFile, name string) bool {
	for _, spec := range file.Syntax().Imports {
		imported, _ := invariants.LiteralString(spec.Path)
		if path.Base(imported) == name && spec.Name == nil || spec.Name != nil && spec.Name.Name == name {
			return !strings.HasPrefix(imported, modulePath)
		}
	}
	return false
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
func literalPath(file *invariants.GoFile, expr ast.Expr) bool {
	expr = ast.Unparen(expr)
	if text, ok := invariants.LiteralString(expr); ok {
		return isAbsolutePath(text)
	}
	parts, _ := pathParts(nil, file, pathPart{expr: expr})
	for _, part := range parts {
		if literalPath(file, part.expr) {
			return true
		}
	}
	return false
}
