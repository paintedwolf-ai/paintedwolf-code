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
		out = append(out, invariants.Exemption{Key: sample, Reason: "a file of the example project in the rendered prompts"})
	}
	for _, schema := range []string{"schemas/ask_user", "schemas/render_view", "schemas/update_progress"} {
		out = append(out, invariants.Exemption{Key: schema, Reason: "relative to the tool definitions; the consumer check requires the schema"})
	}
	return out
}()

// A rule that compares a file or package with a path selects nothing once the
// path moves, and an empty selection looks like a clean repository. Queries
// that take a path check it themselves; this covers every other use. Text whose
// first folder does not exist counts only as an import path of this module, and
// a name without a slash never does: many are ids or relative to other folders.
func rulesNamePathsThatExist(r *invariants.Run) {
	files := r.GoFiles(invariants.Production, rulesDir)
	shared := map[string]map[string]ast.Expr{}
	for _, f := range files {
		if shared[f.Dir] == nil {
			shared[f.Dir] = map[string]ast.Expr{}
		}
		for _, decl := range f.Syntax().Decls {
			if gen, ok := decl.(*ast.GenDecl); ok {
				collectNames(gen, shared[f.Dir])
			}
		}
	}
	named := 0
	for _, f := range files {
		for _, decl := range f.Syntax().Decls {
			names := shared[f.Dir]
			if fn, ok := decl.(*ast.FuncDecl); ok {
				local := map[string]ast.Expr{}
				collectNames(fn, local)
				names = maps.Clone(names)
				maps.Copy(names, local)
			}
			relative := map[ast.Node]bool{}
			ast.Inspect(decl, func(n ast.Node) bool {
				if relative[n] {
					return false
				}
				markRelative(n, names, relative)
				var text string
				switch node := n.(type) {
				case *ast.ImportSpec:
					return false
				case *ast.BasicLit:
					text = constantPrefix(node, names)
				case *ast.BinaryExpr:
					text = constantPrefix(node, names)
				case *ast.CallExpr:
					text = constantPrefix(node, names)
					if _, ok := namedPath(r, text); !ok {
						return true
					}
				}
				if text == "" {
					return true
				}
				if rel, ok := namedPath(r, text); ok {
					named++
					if !pathExists(r, rel) {
						r.ReportAt(n.Pos(), rel, "names %s, which does not exist, so this part of the rule matches nothing; name the current path, or exempt a sample or a path that must stay absent", rel)
					}
				}
				return false
			})
		}
	}
	r.Expect(named, "repository paths named by the rules")
}

// collectNames maps each name bound below node to its constant value, or to the
// call that finds the module's folder. Another variable, a parameter and a name
// bound twice have none, and they hide a package name.
func collectNames(node ast.Node, out map[string]ast.Expr) {
	bind := func(name *ast.Ident, value ast.Expr) {
		if _, seen := out[name.Name]; seen {
			value = nil
		}
		out[name.Name] = value
	}
	ast.Inspect(node, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.StructType:
			return false
		case *ast.Field:
			for _, name := range node.Names {
				bind(name, nil)
			}
		case *ast.AssignStmt:
			for i, target := range node.Lhs {
				if name, ok := target.(*ast.Ident); ok {
					bind(name, moduleFolder(node.Rhs, i))
				}
			}
		case *ast.RangeStmt:
			for _, target := range []ast.Expr{node.Key, node.Value} {
				if name, ok := target.(*ast.Ident); ok && node.Tok == token.DEFINE {
					bind(name, nil)
				}
			}
		case *ast.GenDecl:
			for _, spec := range node.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range value.Names {
					if node.Tok == token.CONST && i < len(value.Values) {
						bind(name, value.Values[i])
					} else {
						bind(name, moduleFolder(value.Values, i))
					}
				}
			}
		}
		return true
	})
}

// moduleFolder returns values[i] where it is the call that finds the module's
// folder.
func moduleFolder(values []ast.Expr, i int) ast.Expr {
	if i < len(values) && isModuleRoot(values[i], nil) {
		return values[i]
	}
	return nil
}

// isModuleRoot reports whether expr is the module's folder, which every path in
// the rules is relative to.
func isModuleRoot(expr ast.Expr, names map[string]ast.Expr) bool {
	expr = ast.Unparen(expr)
	if name, ok := expr.(*ast.Ident); ok {
		expr = names[name.Name]
	}
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	find, ok := call.Fun.(*ast.SelectorExpr)
	return ok && find.Sel.Name == "FindModuleRoot"
}

// constantPrefix returns the text of expr. Where a part is computed at run
// time or a format verb fills it, it returns the directories before that part.
func constantPrefix(expr ast.Expr, constants map[string]ast.Expr) string {
	var fold func(ast.Expr) (string, bool)
	fold = func(expr ast.Expr) (string, bool) {
		switch node := expr.(type) {
		case *ast.ParenExpr:
			return fold(node.X)
		case *ast.BasicLit:
			return invariants.LiteralString(node)
		case *ast.Ident:
			if value := constants[node.Name]; value != nil {
				return fold(value)
			}
		case *ast.BinaryExpr:
			if node.Op == token.ADD {
				if isModuleRoot(node.X, constants) {
					below, complete := fold(node.Y)
					return strings.TrimPrefix(below, "/"), complete
				}
				left, complete := fold(node.X)
				if !complete {
					return left, false
				}
				right, complete := fold(node.Y)
				return left + right, complete
			}
		case *ast.CallExpr:
			return foldJoin(node, constants, fold)
		}
		return "", false
	}
	text, complete := fold(expr)
	if before, _, verb := strings.Cut(text, "%"); verb {
		text, complete = before, false
	}
	if !complete {
		text = text[:strings.LastIndexByte(text, '/')+1]
	}
	return text
}

// joinedParts returns what path.Join or filepath.Join puts together, without
// the module's own folder in front.
func joinedParts(call *ast.CallExpr, constants map[string]ast.Expr) []ast.Expr {
	fun, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || fun.Sel.Name != "Join" || len(call.Args) == 0 {
		return nil
	}
	if pkg, ok := fun.X.(*ast.Ident); !ok || pkg.Name != "path" && pkg.Name != "filepath" {
		return nil
	}
	if isModuleRoot(call.Args[0], constants) {
		return call.Args[1:]
	}
	return call.Args
}

// markRelative adds the literals that n puts behind a folder computed at run
// time. They name nothing in this repository.
func markRelative(n ast.Node, constants map[string]ast.Expr, relative map[ast.Node]bool) {
	var parts []ast.Expr
	switch node := n.(type) {
	case *ast.CallExpr:
		parts = joinedParts(node, constants)
	case *ast.BinaryExpr:
		if node.Op == token.ADD && !isModuleRoot(node.X, constants) {
			parts = []ast.Expr{node.X, node.Y}
		}
	}
	if len(parts) == 0 || constantPrefix(parts[0], constants) != "" {
		return
	}
	for _, part := range parts[1:] {
		if lit, ok := part.(*ast.BasicLit); ok {
			relative[lit] = true
		}
	}
}

func foldJoin(call *ast.CallExpr, constants map[string]ast.Expr, fold func(ast.Expr) (string, bool)) (string, bool) {
	joined := ""
	for _, arg := range joinedParts(call, constants) {
		part, complete := fold(arg)
		if complete {
			joined += strings.Trim(part, "/") + "/"
		} else {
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
