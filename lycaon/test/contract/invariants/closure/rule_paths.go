package closure

import (
	"go/ast"
	"go/token"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const rulesDir = "test/contract/invariants"

var repositoryPath = regexp.MustCompile(`^\.?[\w@-][\w.@-]*(/[\w.@*-]+)+$`)

// sampleProjectPaths belong to the example projects that prompts are rendered
// with, or are relative to a directory that their own check opens.
var sampleProjectPaths = func() []invariants.Exemption {
	var out []invariants.Exemption
	for _, sample := range []string{
		"cmd/main.go", "docs/blueprints/release.md", "internal/a/**", "internal/a/a.go", "internal/a/empty.go",
		"internal/auth/login.go", "internal/foo/bar.go", "internal/new/**", "lycaon/internal/x.go", "lycaon/internal/y.go",
		"pkg/a.go", "pkg/b.go",
	} {
		out = append(out, invariants.Exemption{Call: "check", Finding: "violation", Key: sample, Reason: "a file of the example project in the rendered prompts"})
	}
	for _, schema := range []string{"schemas/ask_user", "schemas/render_view", "schemas/update_progress"} {
		out = append(out, invariants.Exemption{Call: "check", Finding: "violation", Key: schema, Reason: "relative to the tool definitions; the consumer check requires the schema"})
	}
	out = append(out, invariants.Exemption{Call: "check", Finding: "violation", Key: ".paintedwolf/recovery", Reason: "the app's own storage in the example project of the rendered prompts"})
	return out
}()

// A rule that compares a file or package with a path selects nothing once the
// path moves, and an empty selection looks like a clean repository. Queries
// that take a path check it themselves; this covers every other use. Text whose
// first folder does not exist counts only as an import path of this module, and
// a name without a slash never does: many are ids or relative to other folders.
func rulesNamePathsThatExist(r *invariants.Run) {
	files := r.GoFiles(invariants.Production, rulesDir)
	shared := map[string]map[string]scopedBinding{}
	for _, f := range files {
		if shared[f.Dir] == nil {
			shared[f.Dir] = map[string]scopedBinding{}
		}
		pkgScope := []map[string]scopedBinding{shared[f.Dir]}
		for _, decl := range f.Syntax().Decls {
			if gen, ok := decl.(*ast.GenDecl); ok {
				bindGenDecl(gen, shared[f.Dir], pkgScope)
			}
		}
	}
	named := 0
	for _, f := range files {
		baseScopes := []map[string]scopedBinding{shared[f.Dir]}
		for _, decl := range f.Syntax().Decls {
			walkScopedPaths(r, decl, baseScopes, &named)
		}
	}
	r.Expect(named, "repository paths named by the rules")
}

// scopedBinding pairs a constant expression with the lexical scopes active
// where it was declared, so a shadowed inner const resolves its RHS in the
// enclosing scope rather than recursing into itself.
type scopedBinding struct {
	expr   ast.Expr
	scopes []map[string]scopedBinding
}

func bindName(out map[string]scopedBinding, name *ast.Ident, expr ast.Expr, evalScopes []map[string]scopedBinding) {
	if _, seen := out[name.Name]; seen {
		out[name.Name] = scopedBinding{}
		return
	}
	out[name.Name] = scopedBinding{expr: expr, scopes: evalScopes}
}

func bindGenDecl(gen *ast.GenDecl, out map[string]scopedBinding, evalScopes []map[string]scopedBinding) {
	for _, spec := range gen.Specs {
		value, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for i, name := range value.Names {
			if gen.Tok == token.CONST && i < len(value.Values) {
				bindName(out, name, value.Values[i], evalScopes)
			} else {
				bindName(out, name, nil, evalScopes)
			}
		}
	}
}

func bindFieldList(fields *ast.FieldList, out map[string]scopedBinding) {
	if fields == nil {
		return
	}
	for _, field := range fields.List {
		for _, name := range field.Names {
			bindName(out, name, nil, nil)
		}
	}
}

func pushScope(scopes []map[string]scopedBinding) ([]map[string]scopedBinding, map[string]scopedBinding) {
	local := map[string]scopedBinding{}
	next := make([]map[string]scopedBinding, len(scopes)+1)
	copy(next, scopes)
	next[len(scopes)] = local
	return next, local
}

func walkScopedPaths(r *invariants.Run, node ast.Node, scopes []map[string]scopedBinding, named *int) {
	if node == nil {
		return
	}
	switch n := node.(type) {
	case *ast.ImportSpec:
		return
	case *ast.FuncDecl:
		next, local := pushScope(scopes)
		bindFieldList(n.Recv, local)
		if n.Type != nil {
			bindFieldList(n.Type.Params, local)
			bindFieldList(n.Type.Results, local)
		}
		walkScopedPaths(r, n.Body, next, named)
		return
	case *ast.FuncLit:
		next, local := pushScope(scopes)
		if n.Type != nil {
			bindFieldList(n.Type.Params, local)
			bindFieldList(n.Type.Results, local)
		}
		walkScopedPaths(r, n.Body, next, named)
		return
	case *ast.BlockStmt:
		next, local := pushScope(scopes)
		for _, stmt := range n.List {
			walkScopedStmt(r, stmt, next, local, named)
		}
		return
	case *ast.IfStmt:
		next, local := pushScope(scopes)
		if n.Init != nil {
			walkScopedStmt(r, n.Init, next, local, named)
		}
		walkScopedPaths(r, n.Cond, next, named)
		walkScopedPaths(r, n.Body, next, named)
		walkScopedPaths(r, n.Else, next, named)
		return
	case *ast.ForStmt:
		next, local := pushScope(scopes)
		if n.Init != nil {
			walkScopedStmt(r, n.Init, next, local, named)
		}
		walkScopedPaths(r, n.Cond, next, named)
		walkScopedPaths(r, n.Post, next, named)
		walkScopedPaths(r, n.Body, next, named)
		return
	case *ast.RangeStmt:
		next, local := pushScope(scopes)
		walkScopedPaths(r, n.X, scopes, named)
		if n.Tok == token.DEFINE {
			for _, target := range []ast.Expr{n.Key, n.Value} {
				if id, ok := target.(*ast.Ident); ok {
					bindName(local, id, nil, nil)
				}
			}
		} else {
			walkScopedPaths(r, n.Key, next, named)
			walkScopedPaths(r, n.Value, next, named)
		}
		walkScopedPaths(r, n.Body, next, named)
		return
	case *ast.SwitchStmt:
		next, local := pushScope(scopes)
		if n.Init != nil {
			walkScopedStmt(r, n.Init, next, local, named)
		}
		walkScopedPaths(r, n.Tag, next, named)
		walkScopedPaths(r, n.Body, next, named)
		return
	case *ast.TypeSwitchStmt:
		next, local := pushScope(scopes)
		if n.Init != nil {
			walkScopedStmt(r, n.Init, next, local, named)
		}
		if n.Assign != nil {
			walkScopedStmt(r, n.Assign, next, local, named)
		}
		walkScopedPaths(r, n.Body, next, named)
		return
	case *ast.CaseClause:
		for _, expr := range n.List {
			walkScopedPaths(r, expr, scopes, named)
		}
		next, local := pushScope(scopes)
		for _, stmt := range n.Body {
			walkScopedStmt(r, stmt, next, local, named)
		}
		return
	case *ast.CommClause:
		next, local := pushScope(scopes)
		if n.Comm != nil {
			walkScopedStmt(r, n.Comm, next, local, named)
		}
		for _, stmt := range n.Body {
			walkScopedStmt(r, stmt, next, local, named)
		}
		return
	case *ast.BasicLit, *ast.BinaryExpr, *ast.CallExpr:
		text := constantPrefix(n.(ast.Expr), scopes)
		if text != "" {
			if rel, ok := namedPath(r, text); ok {
				*named++
				if !pathExists(r, rel) {
					r.ReportAt(n.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: rel}, "names %s, which does not exist, so this part of the rule matches nothing; name the current path, or exempt a sample or a path that must stay absent", rel)
				}
				return
			}
		}
	}
	ast.Inspect(node, func(child ast.Node) bool {
		if child == nil || child == node {
			return true
		}
		walkScopedPaths(r, child, scopes, named)
		return false
	})
}

func walkScopedStmt(r *invariants.Run, stmt ast.Stmt, scopes []map[string]scopedBinding, local map[string]scopedBinding, named *int) {
	switch s := stmt.(type) {
	case *ast.DeclStmt:
		if gen, ok := s.Decl.(*ast.GenDecl); ok {
			// A local const/var initializer is evaluated before its own name enters scope.
			evalScopes := make([]map[string]scopedBinding, len(scopes))
			copy(evalScopes, scopes)
			evalScopes[len(evalScopes)-1] = maps.Clone(local)
			for _, spec := range gen.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, val := range vs.Values {
						walkScopedPaths(r, val, evalScopes, named)
					}
				}
			}
			bindGenDecl(gen, local, evalScopes)
			return
		}
	case *ast.AssignStmt:
		for _, rhs := range s.Rhs {
			walkScopedPaths(r, rhs, scopes, named)
		}
		if s.Tok == token.DEFINE {
			for _, lhs := range s.Lhs {
				if id, ok := lhs.(*ast.Ident); ok {
					bindName(local, id, nil, nil)
				}
			}
		} else {
			for _, lhs := range s.Lhs {
				walkScopedPaths(r, lhs, scopes, named)
			}
		}
		return
	}
	walkScopedPaths(r, stmt, scopes, named)
}

func lookupScopedBinding(name string, scopes []map[string]scopedBinding) (scopedBinding, bool) {
	for i := len(scopes) - 1; i >= 0; i-- {
		if b, ok := scopes[i][name]; ok {
			return b, true
		}
	}
	return scopedBinding{}, false
}

// constantPrefix returns the text of expr. Where a part is computed at run
// time or a format verb fills it, it returns the directories before that part.
func constantPrefix(expr ast.Expr, scopes []map[string]scopedBinding) string {
	const maxDepth = 32
	visiting := map[ast.Expr]bool{}
	var fold func(ast.Expr, []map[string]scopedBinding, int) (string, bool)
	fold = func(expr ast.Expr, curScopes []map[string]scopedBinding, depth int) (string, bool) {
		if expr == nil || depth > maxDepth || visiting[expr] {
			return "", false
		}
		visiting[expr] = true
		defer delete(visiting, expr)
		switch node := expr.(type) {
		case *ast.ParenExpr:
			return fold(node.X, curScopes, depth+1)
		case *ast.BasicLit:
			return invariants.LiteralString(node)
		case *ast.Ident:
			if b, ok := lookupScopedBinding(node.Name, curScopes); ok && b.expr != nil {
				return fold(b.expr, b.scopes, depth+1)
			}
		case *ast.BinaryExpr:
			if node.Op == token.ADD {
				left, complete := fold(node.X, curScopes, depth+1)
				if !complete {
					return left, false
				}
				right, complete := fold(node.Y, curScopes, depth+1)
				return left + right, complete
			}
		case *ast.CallExpr:
			return foldJoin(node, func(arg ast.Expr) (string, bool) {
				return fold(arg, curScopes, depth+1)
			})
		}
		return "", false
	}
	text, complete := fold(expr, scopes, 0)
	if before, _, verb := strings.Cut(text, "%"); verb {
		text, complete = before, false
	}
	if !complete {
		text = text[:strings.LastIndexByte(text, '/')+1]
	}
	return text
}

// foldJoin returns the text of path.Join and filepath.Join. Leading parts
// computed at run time are the folder that the rest is relative to.
func foldJoin(call *ast.CallExpr, fold func(ast.Expr) (string, bool)) (string, bool) {
	fun, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || fun.Sel.Name != "Join" {
		return "", false
	}
	if pkg, ok := fun.X.(*ast.Ident); !ok || pkg.Name != "path" && pkg.Name != "filepath" {
		return "", false
	}
	joined := ""
	for _, arg := range call.Args {
		part, complete := fold(arg)
		if complete {
			joined += strings.Trim(part, "/") + "/"
		} else if joined != "" {
			return joined + part, false
		}
	}
	return strings.TrimSuffix(joined, "/"), joined != ""
}

// namedPath returns the repository path in text: a file, a directory, an
// import path, or one of these with a ":function" or "#pointer" suffix.
func namedPath(r *invariants.Run, text string) (string, bool) {
	if i := strings.IndexAny(text, ":#"); i >= 0 {
		text = text[:i]
	}
	text, imported := strings.CutPrefix(text, r.Go().Module+"/")
	text = strings.TrimSuffix(text, "/")
	if !repositoryPath.MatchString(text) {
		return "", false
	}
	root, _, _ := strings.Cut(text, "/")
	return text, imported || matchesPath(r, root)
}

// pathExists accepts "package.Symbol" for a package that exists.
func pathExists(r *invariants.Run, rel string) bool {
	if matchesPath(r, rel) {
		return true
	}
	dir, base := path.Split(rel)
	pkg, _, symbol := strings.Cut(base, ".")
	return symbol && !strings.HasSuffix(base, ".go") && isDirectory(r, dir+pkg)
}

func matchesPath(r *invariants.Run, rel string) bool {
	for _, base := range []string{"", "lycaon/"} {
		if found, err := filepath.Glob(r.Path(base + rel)); err == nil && len(found) > 0 {
			return true
		}
	}
	return false
}

func isDirectory(r *invariants.Run, rel string) bool {
	info, err := os.Stat(r.Path("lycaon/" + rel))
	return err == nil && info.IsDir()
}
