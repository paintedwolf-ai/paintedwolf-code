package contract

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// hostVarKey is a key a SetHostVar call writes: an exact path, a dotted prefix
// completed at run time, or a named constant.
type hostVarKey struct {
	value    string
	prefix   bool
	constant string
}

// Every host variable a workflow writes has a reader: a real read of its key
// outside the SetHostVar key argument that produced it and outside deletions.
func TestHostVarProducerConsumerClosure(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(contractcheck.RepoRoot(t), "lycaon", "internal")
	corpus, err := contractcheck.LoadGoASTCorpusMode(dir, parser.SkipObjectResolution)
	contractcheck.FailErr(t, "load internal corpus", err)
	astFiles := make([]*ast.File, 0, len(corpus.Production()))
	for _, file := range corpus.Production() {
		astFiles = append(astFiles, file.AST)
	}
	keysCount, orphans := hostVarOrphans(astFiles)
	if keysCount == 0 {
		t.Fatal("no SetHostVar key found in lycaon/internal")
	}
	if len(orphans) > 0 {
		t.Errorf("host variables written with no reader: %v", orphans)
	}
}

func TestHostVarClosureIgnoresDeletionAsReader(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", `package fixture
const staleKey = "stale_only_deleted"
func writeAndClean(vars map[string]any) {
	vars = SetHostVar(vars, "ephemeral_only_deleted", true)
	vars = SetHostVar(vars, staleKey, true)
	delete(vars, "ephemeral_only_deleted")
	delete(vars, staleKey)
}
`, parser.SkipObjectResolution)
	contractcheck.FailErr(t, "parse fixture", err)
	_, orphans := hostVarOrphans([]*ast.File{file})
	if len(orphans) != 2 {
		t.Fatalf("orphans = %v, want both deleted-only keys reported", orphans)
	}
}

func TestHostVarClosureRequiresActualReads(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", `package fixture
func exercise(vars map[string]any, keyFor func(any) string) {
	vars = SetHostVar(vars, "bare_literal_only", true)
	_ = "bare_literal_only"

	vars = SetHostVar(vars, "map_write_only", true)
	vars["map_write_only"] = false

	vars = SetHostVar(vars, "read_inside_delete", "target")
	delete(vars, keyFor(vars["read_inside_delete"]))
}
`, parser.SkipObjectResolution)
	contractcheck.FailErr(t, "parse fixture", err)
	_, orphans := hostVarOrphans([]*ast.File{file})
	want := []string{"bare_literal_only", "map_write_only"}
	if len(orphans) != len(want) || orphans[0] != want[0] || orphans[1] != want[1] {
		t.Fatalf("orphans = %v, want %v", orphans, want)
	}
}

func hostVarOrphans(files []*ast.File) (int, []string) {
	constants := map[string]string{}
	constantDecls := map[ast.Node]bool{}
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				value := spec.(*ast.ValueSpec)
				for i, name := range value.Names {
					if i >= len(value.Values) {
						continue
					}
					if lit, ok := value.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						text, _ := strconv.Unquote(lit.Value)
						constants[name.Name] = text
						constantDecls[lit] = true
						constantDecls[name] = true
					}
				}
			}
		}
	}

	keys := map[string]hostVarKey{}
	writeIndexes := map[*ast.IndexExpr]bool{}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CallExpr:
				if calleeName(node.Fun) == "SetHostVar" && len(node.Args) >= 2 {
					if key, ok := hostVarKeyOf(node.Args[1], constants); ok {
						keys[key.value+"|"+key.constant] = key
					}
				}
			case *ast.AssignStmt:
				for _, lhs := range node.Lhs {
					if idx, ok := lhs.(*ast.IndexExpr); ok {
						writeIndexes[idx] = true
					}
				}
			}
			return true
		})
	}

	literals := map[string]bool{}
	identifiers := map[string]bool{}
	recordKeyExpr := func(expr ast.Expr) {
		var walk func(ast.Expr)
		walk = func(e ast.Expr) {
			if e == nil {
				return
			}
			switch node := e.(type) {
			case *ast.ParenExpr:
				walk(node.X)
			case *ast.BasicLit:
				if node.Kind == token.STRING && !constantDecls[node] {
					if text, err := strconv.Unquote(node.Value); err == nil {
						literals[text] = true
					}
				}
			case *ast.Ident:
				if !constantDecls[node] {
					identifiers[node.Name] = true
				}
			case *ast.SelectorExpr:
				if !constantDecls[node.Sel] {
					identifiers[node.Sel.Name] = true
				}
			case *ast.BinaryExpr:
				if node.Op == token.ADD {
					walk(node.X)
					walk(node.Y)
				}
			}
		}
		walk(expr)
	}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.IndexExpr:
				if !writeIndexes[node] {
					recordKeyExpr(node.Index)
				}
			case *ast.CallExpr:
				name := calleeName(node.Fun)
				for i, arg := range node.Args {
					if (name == "SetHostVar" || name == "delete") && i == 1 {
						// Do not credit the key being written or deleted, while still
						// letting ast.Inspect descend into nested reads inside arg.
						continue
					}
					recordKeyExpr(arg)
				}
			case *ast.BinaryExpr:
				if node.Op == token.EQL || node.Op == token.NEQ {
					recordKeyExpr(node.X)
					recordKeyExpr(node.Y)
				}
			case *ast.CaseClause:
				for _, expr := range node.List {
					recordKeyExpr(expr)
				}
			}
			return true
		})
	}

	var orphans []string
	for _, key := range keys {
		if !hostVarKeyRead(key, literals, identifiers) {
			label := key.value
			if key.constant != "" {
				label = key.constant + " (" + key.value + ")"
			}
			orphans = append(orphans, label)
		}
	}
	sort.Strings(orphans)
	return len(keys), orphans
}

func calleeName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

func hostVarKeyOf(arg ast.Expr, constants map[string]string) (hostVarKey, bool) {
	switch a := arg.(type) {
	case *ast.BasicLit:
		if text, err := strconv.Unquote(a.Value); err == nil && a.Kind == token.STRING {
			return hostVarKey{value: text}, true
		}
	case *ast.BinaryExpr:
		if a.Op != token.ADD {
			return hostVarKey{}, false
		}
		left, ok := hostVarKeyOf(a.X, constants)
		if !ok || left.constant != "" {
			return hostVarKey{}, false
		}
		return hostVarKey{value: left.value, prefix: true}, true
	case *ast.Ident:
		if value, ok := constants[a.Name]; ok {
			return hostVarKey{value: value, constant: a.Name}, true
		}
	case *ast.SelectorExpr:
		if value, ok := constants[a.Sel.Name]; ok {
			return hostVarKey{value: value, constant: a.Sel.Name}, true
		}
	}
	return hostVarKey{}, false
}

func hostVarKeyRead(key hostVarKey, literals, identifiers map[string]bool) bool {
	if key.constant != "" && identifiers[key.constant] {
		return true
	}
	if literals[key.value] {
		return true
	}
	for literal := range literals {
		// A reader completing a dotted prefix at run time reads every key under it.
		if strings.HasSuffix(literal, ".") && strings.HasPrefix(key.value, literal) {
			return true
		}
		if key.prefix && strings.HasPrefix(literal, key.value) {
			return true
		}
	}
	return key.prefix && literals[strings.TrimSuffix(key.value, ".")]
}
