package contract

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

var (
	databaseEnginePath = reflect.TypeFor[shell.Invocation]().PkgPath()
	databasePathsPath  = reflect.TypeFor[projectpaths.PathError]().PkgPath()
)

// Model-visible text on the managed database path comes from Pongo2, OAR or
// skill resources. Go producers on that path supply host values and typed
// codes only. The producer set is derived from the row-key inventory, the
// facts the database policies alone require, the engine's stderr sink, the
// guidance renders and streams of code that drives the engine, renders whose
// facts the database projection builds, and every refusal a database operand
// can meet, whatever its code: the path refusals all operands go through, and
// the refusals of code that asks whether an operand is a database. Names that
// queries can see are model text too, so none may carry an internal name of
// the engine.
func TestDatabaseModelTextProducersEmitFactsOnly(t *testing.T) {
	t.Parallel()
	inv := loadDatabaseProducers(t, filepath.Join(contractcheck.RepoRoot(t), "lycaon"))
	violations, visible := queryVisibleInternalNames(t)
	for _, p := range inv.producers {
		violations = append(violations, inv.check(p)...)
	}
	for _, lit := range inv.claims {
		violations = append(violations, inv.checkLiteral(lit.file, lit.lit)...)
	}
	names := make([]string, 0, len(inv.producers))
	for _, p := range inv.producers {
		names = append(names, p.file.pkg+"."+p.name+" ("+strings.Join(p.roles, ",")+")")
	}
	sort.Strings(names)
	t.Logf("%d producers, %d row keys, %d owned facts, %d claim literals, %d query-visible names (internal: %s):\n%s", len(names), len(inv.rowKeys), len(inv.facts), len(inv.claims), visible, strings.Join(engineInternalNames(), ","), strings.Join(names, "\n"))
	if len(names) == 0 || len(inv.facts) == 0 || len(inv.claims) == 0 || visible == 0 {
		t.Fatal("database producer inventory is empty")
	}
	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("database producers emit Go-authored text:\n%s", strings.Join(violations, "\n"))
	}
}

// engineInternalNames are the module codename and the engine's root
// directory, both read from the engine import path.
func engineInternalNames() []string {
	rest, _ := strings.CutPrefix(databaseEnginePath, "github.com/")
	parts := strings.Split(rest, "/")
	engine := parts[slices.Index(parts, "internal")+1]
	return []string{parts[1], engine}
}

var identifierPart = regexp.MustCompile(`[A-Za-z0-9]+`)

// queryVisibleInternalNames checks every schema alias, relation name and
// declaration that sqlite_schema, .tables or .schema can show.
func queryVisibleInternalNames(t *testing.T) ([]string, int) {
	t.Helper()
	objects, err := schema.Objects()
	contractcheck.FailErr(t, "load workspace schema", err)
	names := []string{"main", "temp", schema.CatalogSchema}
	for _, o := range objects {
		names = append(names, o.Qualified(), o.SQL, o.PhysicalSQL())
	}
	internal := engineInternalNames()
	var out []string
	for _, name := range names {
		for _, part := range identifierPart.FindAllString(name, -1) {
			if slices.Contains(internal, strings.ToLower(part)) {
				out = append(out, "query-visible name carries internal "+strconv.Quote(part)+": "+strconv.Quote(name))
			}
		}
	}
	return out, len(names)
}

type producerFile struct {
	pkg, rel string
	fset     *token.FileSet
	ast      *ast.File
	imports  map[string]string // local name → import path
}

type producer struct {
	file  *producerFile
	name  string
	body  ast.Node
	roles []string
}

type claimLiteral struct {
	file *producerFile
	lit  *ast.CompositeLit
}

type databaseProducers struct {
	files     []*producerFile
	funcs     map[string]*ast.FuncDecl // import path + "." + name
	funcFile  map[*ast.FuncDecl]*producerFile
	rowKeys   map[string]bool
	facts     map[string]bool
	producers []producer
	claims    []claimLiteral
}

func loadDatabaseProducers(t *testing.T, module string) *databaseProducers {
	t.Helper()
	inv := &databaseProducers{funcs: map[string]*ast.FuncDecl{}, funcFile: map[*ast.FuncDecl]*producerFile{}, rowKeys: map[string]bool{}, facts: map[string]bool{}}
	err := filepath.WalkDir(filepath.Join(module, "internal"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" || d.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(module, path)
		pf := &producerFile{pkg: "github.com/lycaon/lycaon/" + filepath.ToSlash(filepath.Dir(rel)), rel: filepath.ToSlash(rel), fset: fset, ast: f, imports: map[string]string{}}
		for _, imp := range f.Imports {
			ip, _ := strconv.Unquote(imp.Path.Value)
			name := ip[strings.LastIndex(ip, "/")+1:]
			if imp.Name != nil {
				name = imp.Name.Name
			}
			pf.imports[name] = ip
		}
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil && fn.Recv == nil {
				inv.funcs[pf.pkg+"."+fn.Name.Name] = fn
				inv.funcFile[fn] = pf
			}
		}
		inv.files = append(inv.files, pf)
		return nil
	})
	contractcheck.FailErr(t, "parse internal packages", err)

	// Row keys are the literal map keys the projection's own clear removes.
	row := map[string]any{}
	for _, f := range inv.files {
		ast.Inspect(f.ast, func(n ast.Node) bool {
			if key, _, ok := mapWrite(n); ok {
				row[key] = true
			}
			return true
		})
	}
	written := slices.Collect(maps.Keys(row))
	prompts.ClearDatabaseClaims(row)
	for _, key := range written {
		if _, kept := row[key]; !kept {
			inv.rowKeys[key] = true
		}
	}
	// The projection file is the one that declares that clear.
	projection := inv.funcFile[inv.funcs[runtime.FuncForPC(reflect.ValueOf(prompts.ClearDatabaseClaims).Pointer()).Name()]]
	if projection == nil {
		t.Fatal("database projection file not found")
	}
	// Facts owned by this path are those only database reject codes require.
	codes := map[string]bool{}
	declared := inv.declaredCodes()
	for _, f := range inv.files {
		if f.drivesEngine() {
			for _, code := range rejectCodes(f.ast, declared) {
				codes[code] = true
			}
		}
	}
	cfg, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load hint registry", err)
	shared := map[string]bool{}
	for code, entry := range cfg.HintCodes {
		for _, fact := range entry.RequiresFacts {
			name := strings.TrimPrefix(fact, "paintedwolf.")
			if codes[code] {
				inv.facts[name] = true
			} else {
				shared[name] = true
			}
		}
	}
	for name := range shared {
		delete(inv.facts, name)
	}

	claimTypes := map[string]bool{}
	for _, f := range inv.files {
		for _, decl := range f.ast.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			var roles []string
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if key, value, ok := mapWrite(n); ok {
					if inv.rowKeys[key] {
						roles = appendRole(roles, "row")
						if lit, ok := ast.Unparen(value).(*ast.CompositeLit); ok {
							claimTypes[typeName(lit.Type)] = true
						}
					}
					if inv.facts[key] {
						roles = appendRole(roles, "feedback")
					}
				}
				if call, ok := n.(*ast.CallExpr); ok {
					if f.pkg == databaseEnginePath && streamWrite(call, "Stderr") {
						roles = appendRole(roles, "engine-stderr")
					}
					if guidanceRender(f, call) && (f.drivesEngine() || inv.buildsFacts(f, call.Args[len(call.Args)-1], projection)) {
						roles = appendRole(roles, "guidance")
					}
				}
				return true
			})
			if inv.refusesOperand(f, fn.Body) {
				roles = appendRole(roles, "refusal")
			}
			if f.drivesEngine() && callsEngine(f, fn.Body) && writesStream(fn.Body, "Error") {
				roles = appendRole(roles, "command-stderr")
			}
			if len(roles) > 0 {
				inv.producers = append(inv.producers, producer{file: f, name: fn.Name.Name, body: fn.Body, roles: roles})
			}
		}
	}
	for _, f := range inv.files {
		ast.Inspect(f.ast, func(n ast.Node) bool {
			if lit, ok := n.(*ast.CompositeLit); ok && claimTypes[typeName(lit.Type)] {
				inv.claims = append(inv.claims, claimLiteral{f, lit})
			}
			return true
		})
	}
	return inv
}

// refusesOperand reports a body that builds a path refusal, or that refuses
// after it asked the database code about an operand.
func (inv *databaseProducers) refusesOperand(f *producerFile, body ast.Node) bool {
	path, asks, refuses := false, false, false
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CompositeLit:
			path = path || typeName(x.Type) == "PathError" && inv.projectPath(f, x.Type)
			refuses = refuses || typeName(x.Type) == "ToolReject"
		case *ast.CallExpr:
			refuses = refuses || typeName(x.Fun) == "RejectInvalidArguments"
			if _, callee := inv.callee(f, x); callee != nil && callee.pkg == databasePathsPath && callee.drivesEngine() {
				asks = true
			}
		}
		return true
	})
	return path || asks && refuses
}

// projectPath reports a type of the path package, not one of io/fs or os.
func (inv *databaseProducers) projectPath(f *producerFile, e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return f.pkg == databasePathsPath
	}
	return f.imports[typeName(sel.X)] == databasePathsPath
}

// buildsFacts reports a facts argument built by a function of the given file.
func (inv *databaseProducers) buildsFacts(f *producerFile, facts ast.Expr, file *producerFile) bool {
	found := false
	ast.Inspect(facts, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if _, callee := inv.callee(f, call); callee == file {
				found = true
			}
		}
		return !found
	})
	return found
}

func appendRole(roles []string, role string) []string {
	if slices.Contains(roles, role) {
		return roles
	}
	return append(roles, role)
}

func (f *producerFile) drivesEngine() bool {
	if f.pkg == databaseEnginePath {
		return true
	}
	for _, ip := range f.imports {
		if ip == databaseEnginePath {
			return true
		}
	}
	return false
}

func (f *producerFile) pos(n ast.Node) string {
	return f.rel + ":" + strconv.Itoa(f.fset.Position(n.Pos()).Line)
}

func typeName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		return t.Sel.Name
	}
	return ""
}

// fileStringConsts collects package-level string constants declared in f.
func fileStringConsts(f *ast.File) map[string]string {
	consts := map[string]string{}
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if i < len(vs.Values) {
					if s, ok := stringLit(vs.Values[i]); ok {
						consts[name.Name] = s
					}
				}
			}
		}
	}
	return consts
}

// declaredCodes maps each code value the policycode package declares to its ID.
func (inv *databaseProducers) declaredCodes() map[string]string {
	out := map[string]string{}
	pkg := reflect.TypeFor[policycode.Code]().PkgPath()
	for _, f := range inv.files {
		if f.pkg != pkg {
			continue
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok || len(spec.Values) != len(spec.Names) {
				return true
			}
			for i, value := range spec.Values {
				if lit, ok := value.(*ast.CompositeLit); ok && typeName(lit.Type) == "Code" && len(lit.Elts) > 0 {
					if id, ok := stringLit(lit.Elts[0]); ok {
						out[spec.Names[i].Name] = id
					}
				}
			}
			return true
		})
	}
	return out
}

// rejectCodes lists the constant codes of reject literals in a file, resolving
// declared codes, package string constants and local assignments to the Code
// field.
func rejectCodes(f *ast.File, declared map[string]string) []string {
	consts := fileStringConsts(f)
	resolve := func(e ast.Expr) (string, bool) {
		if s, ok := stringLit(e); ok {
			return s, true
		}
		if id, ok := ast.Unparen(e).(*ast.Ident); ok {
			s, found := consts[id.Name]
			return s, found
		}
		if sel, ok := ast.Unparen(e).(*ast.SelectorExpr); ok && typeName(sel.X) == "policycode" {
			s, found := declared[sel.Sel.Name]
			return s, found
		}
		return "", false
	}
	var out []string
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		locals := map[string][]string{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
				return true
			}
			if id, ok := assign.Lhs[0].(*ast.Ident); ok {
				if s, ok := resolve(assign.Rhs[0]); ok {
					locals[id.Name] = append(locals[id.Name], s)
				}
			}
			return true
		})
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || typeName(lit.Type) != "ToolReject" {
				return true
			}
			for _, elt := range lit.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok || typeName(kv.Key) != "Code" {
					continue
				}
				if s, ok := resolve(kv.Value); ok {
					out = append(out, s)
				} else if id, ok := ast.Unparen(kv.Value).(*ast.Ident); ok {
					out = append(out, locals[id.Name]...)
				}
			}
			return true
		})
	}
	return out
}

func stringLit(e ast.Expr) (string, bool) {
	lit, ok := ast.Unparen(e).(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

// mapWrite reports a constant-keyed map entry: m["k"] = v or {"k": v}.
func mapWrite(n ast.Node) (string, ast.Expr, bool) {
	switch x := n.(type) {
	case *ast.AssignStmt:
		if len(x.Lhs) == 1 && len(x.Rhs) == 1 {
			if idx, ok := x.Lhs[0].(*ast.IndexExpr); ok {
				if key, ok := stringLit(idx.Index); ok {
					return key, x.Rhs[0], true
				}
			}
		}
	case *ast.KeyValueExpr:
		if key, ok := stringLit(x.Key); ok {
			return key, x.Value, true
		}
	}
	return "", nil, false
}

var fprint = map[string]bool{"Fprintf": true, "Fprint": true, "Fprintln": true}

// streamWrite reports fmt.Fprint* or io.WriteString into a selector named field.
func streamWrite(call *ast.CallExpr, field string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || len(call.Args) == 0 {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || !(pkg.Name == "fmt" && fprint[sel.Sel.Name] || pkg.Name == "io" && sel.Sel.Name == "WriteString") {
		return false
	}
	w, ok := ast.Unparen(call.Args[0]).(*ast.SelectorExpr)
	return ok && w.Sel.Name == field
}

func writesStream(body ast.Node, field string) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && streamWrite(call, field) {
			found = true
		}
		return !found
	})
	return found
}

func callsEngine(f *producerFile, body ast.Node) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && f.imports[id.Name] == databaseEnginePath {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

func guidanceRender(f *producerFile, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && strings.HasSuffix(f.imports[id.Name], "/internal/guidance") && strings.HasPrefix(sel.Sel.Name, "RenderGuidance")
}

func (inv *databaseProducers) check(p producer) []string {
	var out []string
	ast.Inspect(p.body, func(n ast.Node) bool {
		if _, value, ok := mapWrite(n); ok {
			out = append(out, inv.checkValue(p.file, value, 0)...)
		}
		if lit, ok := n.(*ast.CompositeLit); ok && typeName(lit.Type) == "PathError" && inv.projectPath(p.file, lit.Type) {
			out = append(out, inv.checkLiteral(p.file, lit)...)
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if streamWrite(call, "Stderr") && p.file.pkg == databaseEnginePath || streamWrite(call, "Error") && slices.Contains(p.roles, "command-stderr") {
			out = append(out, inv.checkLine(p.file, call)...)
		}
		if guidanceRender(p.file, call) {
			facts := call.Args[len(call.Args)-1]
			out = append(out, inv.checkValue(p.file, facts, 0)...)
			if ref, ok := stringLit(call.Args[len(call.Args)-2]); !ok || ref == "" {
				out = append(out, p.file.pos(call)+": guidance reference is not a constant pack template")
			}
		}
		return true
	})
	return out
}

func (inv *databaseProducers) checkLiteral(f *producerFile, lit *ast.CompositeLit) []string {
	var out []string
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			out = append(out, inv.checkValue(f, kv.Value, 0)...)
		} else {
			out = append(out, inv.checkValue(f, elt, 0)...)
		}
	}
	return out
}

var formatVerb = regexp.MustCompile(`%[-+# 0-9.*\[\]]*[a-zA-Z%]`)
var factToken = regexp.MustCompile(`^([a-z0-9_]+:|[a-z_][a-z0-9_]*=\S*|V+)$`)

// checkLine allows one program prefix followed by key=value tokens whose
// values are host arguments. Error text is diagnostic prose.
func (inv *databaseProducers) checkLine(f *producerFile, call *ast.CallExpr) []string {
	var out []string
	sel := call.Fun.(*ast.SelectorExpr)
	args := call.Args[1:]
	if sel.Sel.Name == "Fprintf" && len(args) > 0 {
		out = append(out, checkFormat(f, args[0])...)
		args = args[1:]
	}
	for _, arg := range args {
		if _, ok := stringLit(arg); ok {
			out = append(out, checkFormat(f, arg)...)
			continue
		}
		out = append(out, inv.checkValue(f, arg, 0)...)
	}
	return out
}

func checkFormat(f *producerFile, e ast.Expr) []string {
	s, ok := stringLit(e)
	if !ok {
		return []string{f.pos(e) + ": stream format is not a constant"}
	}
	for _, tok := range strings.Fields(formatVerb.ReplaceAllString(s, "V")) {
		if !factToken.MatchString(tok) {
			return []string{f.pos(e) + ": stream line carries prose " + strconv.Quote(s)}
		}
	}
	return nil
}

// checkValue rejects whitespace-bearing literals and error text, following
// calls into module functions that build the value.
func (inv *databaseProducers) checkValue(f *producerFile, e ast.Expr, depth int) []string {
	var out []string
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.BasicLit:
			if s, ok := stringLit(x); ok && strings.IndexFunc(s, unicode.IsSpace) >= 0 {
				out = append(out, f.pos(x)+": literal text "+strconv.Quote(s))
			}
		case *ast.CallExpr:
			sel, isSel := x.Fun.(*ast.SelectorExpr)
			if isSel && sel.Sel.Name == "Error" && len(x.Args) == 0 {
				out = append(out, f.pos(x)+": error text")
				return false
			}
			if isSel && typeName(sel.X) == "fmt" && strings.HasPrefix(sel.Sel.Name, "Sprint") && len(x.Args) > 0 {
				if sel.Sel.Name == "Sprintf" {
					out = append(out, checkFormat(f, x.Args[0])...)
				}
				for _, arg := range x.Args[1:] {
					out = append(out, inv.checkValue(f, arg, depth)...)
				}
				return false
			}
			if fn, callee := inv.callee(f, x); fn != nil && depth < 3 {
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if ret, ok := n.(*ast.ReturnStmt); ok {
						for _, r := range ret.Results {
							out = append(out, inv.checkValue(callee, r, depth+1)...)
						}
					}
					if _, ok := n.(*ast.FuncLit); ok {
						return false
					}
					return true
				})
			}
		}
		return true
	})
	return out
}

func (inv *databaseProducers) callee(f *producerFile, call *ast.CallExpr) (*ast.FuncDecl, *producerFile) {
	var key string
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		key = f.pkg + "." + fun.Name
	case *ast.SelectorExpr:
		id, ok := fun.X.(*ast.Ident)
		if !ok || f.imports[id.Name] == "" {
			return nil, nil
		}
		key = f.imports[id.Name] + "." + fun.Sel.Name
	default:
		return nil, nil
	}
	fn := inv.funcs[key]
	if fn == nil {
		return nil, nil
	}
	return fn, inv.funcFile[fn]
}
