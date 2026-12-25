package storedrecords

import (
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/callgraph"
)

const (
	module     = "github.com/lycaon/lycaon"
	dbPackage  = module + "/internal/db"
	queriesDir = "lycaon/internal/db/queries"
)

// function is one production function with the values its variables take.
type function struct {
	obj    *types.Func
	rel    string
	info   *types.Info
	decl   *ast.FuncDecl
	params []*types.Var
	values map[types.Object][]ast.Expr
	// appended are the parts added to a text, in order.
	appended map[types.Object][]ast.Expr
	// scanned are the result columns read into a variable or its fields.
	scanned map[types.Object][]scanned
	// bound are the variables a call's results go to; returned are the
	// expressions the function returns.
	bound    map[*ast.CallExpr][]ast.Expr
	returned []ast.Expr
	calls    map[*ast.CallExpr][]*types.Func
}

// scanned is one destination of a Scan: the row it reads, the position of the
// column, and the field it goes to.
type scanned struct {
	row    ast.Expr
	column int
	field  string
}

type site struct {
	in   *function
	call *ast.CallExpr
}

type scanner struct {
	fset    *token.FileSet
	queries map[string]statement
	columns map[string]map[string]bool
	funcs   map[*types.Func]*function
	order   []*function
	callers map[*types.Func][]site
	// records are the types a table's rows are read into.
	records map[string]map[string]bool
	// loads are the functions that hand out a table's records.
	loads map[string]map[*types.Func]bool
	found map[string]string
	// doors are the module's functions that run a statement they are handed.
	doors map[*types.Func]door
	runs  map[*ast.CallExpr][]executed
	// globals are the package-level variables; reassigned are those that a
	// function sets.
	globals    map[types.Object]global
	reassigned map[types.Object]bool
}

func scan(r *invariants.Run) (map[string]string, int) {
	queries, err := statements(r.Tree(queriesDir, ".sql"))
	r.Must(err)
	columns := map[string]map[string]bool{}
	createdTables(r.Text(invariants.SchemaPath), columns)
	r.Expect(len(columns), "tables of the schema")
	prog := callgraph.New(r.Types(), module)
	s := &scanner{
		fset: prog.Fset, queries: queries, columns: columns, funcs: map[*types.Func]*function{}, callers: map[*types.Func][]site{},
		records: map[string]map[string]bool{}, loads: map[string]map[*types.Func]bool{}, found: map[string]string{},
		doors: map[*types.Func]door{}, runs: map[*ast.CallExpr][]executed{}, globals: map[types.Object]global{}, reassigned: map[types.Object]bool{},
	}
	for _, pkg := range productPackages(r, prog) {
		for i, file := range pkg.Syntax() {
			// The generated methods are read from their queries.
			if strings.HasSuffix(pkg.Files[i].Rel, ".sql.go") {
				continue
			}
			for _, decl := range file.Decls {
				switch decl := decl.(type) {
				case *ast.FuncDecl:
					if decl.Body != nil {
						s.index(r, prog, pkg, pkg.Files[i], decl)
					}
				case *ast.GenDecl:
					s.indexGlobals(r, prog, pkg, pkg.Files[i], decl)
				}
			}
		}
	}
	for _, fn := range s.order {
		for obj := range fn.values {
			if g, ok := s.globals[obj]; ok && g.in != fn {
				s.reassigned[obj] = true
			}
		}
	}
	s.findDoors()
	s.findDeclaredTables()
	s.findRecords()
	writes := 0
	for _, fn := range s.order {
		for call := range fn.calls {
			for _, run := range s.executes(fn, call) {
				if run.unread {
					s.reportUnread(fn, call, run)
					continue
				}
				if run.table == "" {
					continue
				}
				writes++
				if !s.refusesChanged(fn, call, run) && !s.checkedBefore(fn, call, run) {
					s.checkWrite(fn, call, run)
				}
			}
		}
	}
	return s.found, writes
}

// productPackages are the engine's packages and the commands built from them,
// without the support of tests.
func productPackages(r *invariants.Run, prog *callgraph.Program) []*invariants.TypedPackage {
	var out []*invariants.TypedPackage
	for _, pkg := range prog.Scanned {
		if !strings.HasPrefix(pkg.Path, module+"/internal/test") {
			out = append(out, pkg)
		}
	}
	typed := r.Types()
	for _, name := range typed.Order {
		if strings.HasPrefix(name, module+"/cmd/") {
			out = append(out, typed.Packages[name])
		}
	}
	return out
}

// findDeclaredTables adds the tables that code declares for stores of its own.
func (s *scanner) findDeclaredTables() {
	for _, fn := range s.order {
		for call := range fn.calls {
			d, ok := s.doorOf(fn, call)
			if !ok || d.text >= len(call.Args) {
				continue
			}
			for _, text := range s.texts(fn, call.Args[d.text], map[types.Object]bool{}) {
				declared := map[string]map[string]bool{}
				createdTables(text, declared)
				for table, columns := range declared {
					if _, known := s.columns[table]; !known {
						s.columns[table] = columns
					}
				}
			}
		}
	}
}

func (s *scanner) index(r *invariants.Run, prog *callgraph.Program, pkg *invariants.TypedPackage, file *invariants.GoFile, decl *ast.FuncDecl) {
	obj, ok := pkg.Info.Defs[decl.Name].(*types.Func)
	if !ok {
		r.Fatalf("%s: %s has no function object", file.Rel, decl.Name.Name)
	}
	fn := newFunction(obj, pkg, file, decl)
	for i := range obj.Signature().Params().Len() {
		fn.params = append(fn.params, obj.Signature().Params().At(i))
	}
	fn.returned = returnedBy(decl.Body)
	s.indexValues(r, prog, file, fn, decl.Body)
	s.funcs[obj] = fn
	s.order = append(s.order, fn)
}

func newFunction(obj *types.Func, pkg *invariants.TypedPackage, file *invariants.GoFile, decl *ast.FuncDecl) *function {
	return &function{obj: obj, rel: file.Rel, info: pkg.Info, decl: decl, values: map[types.Object][]ast.Expr{}, calls: map[*ast.CallExpr][]*types.Func{},
		appended: map[types.Object][]ast.Expr{}, scanned: map[types.Object][]scanned{}, bound: map[*ast.CallExpr][]ast.Expr{}}
}

// indexGlobals records what the variables of a package hold from the start. A
// variable that holds functions is read like one.
func (s *scanner) indexGlobals(r *invariants.Run, prog *callgraph.Program, pkg *invariants.TypedPackage, file *invariants.GoFile, decl *ast.GenDecl) {
	if decl.Tok != token.VAR {
		return
	}
	for _, spec := range decl.Specs {
		spec := spec.(*ast.ValueSpec)
		for i, name := range spec.Names {
			obj := pkg.Info.Defs[name]
			if obj == nil {
				continue
			}
			g := global{in: newFunction(types.NewFunc(name.Pos(), obj.Pkg(), name.Name, types.NewSignatureType(nil, nil, nil, nil, nil, false)), pkg, file, &ast.FuncDecl{Name: name})}
			if embedded := embeddedFile(decl.Doc, spec.Doc); embedded != "" && !isNamed(obj.Type(), "embed", "FS") {
				text := r.Text(path.Join("lycaon", path.Dir(file.Rel), embedded))
				g.embedded = &text
			}
			if len(spec.Values) == len(spec.Names) {
				g.value = spec.Values[i]
				s.indexValues(r, prog, file, g.in, g.value)
			}
			s.globals[obj] = g
			if len(g.in.calls) > 0 {
				s.order = append(s.order, g.in)
			}
		}
	}
}

// embeddedFile is the SQL file that a declaration embeds.
func embeddedFile(docs ...*ast.CommentGroup) string {
	for _, doc := range docs {
		if doc == nil {
			continue
		}
		for _, comment := range doc.List {
			if name, ok := strings.CutPrefix(comment.Text, "//go:embed "); ok && strings.HasSuffix(name, ".sql") {
				return strings.TrimSpace(name)
			}
		}
	}
	return ""
}

func (s *scanner) indexValues(r *invariants.Run, prog *callgraph.Program, file *invariants.GoFile, fn *function, node ast.Node) {
	ast.Inspect(node, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if call, ok := ast.Unparen(n.Rhs[0]).(*ast.CallExpr); ok && len(n.Rhs) == 1 {
				fn.bound[call] = n.Lhs
			}
			if n.Tok == token.ADD_ASSIGN {
				fn.appendText(n.Lhs[0], n.Rhs[0])
			}
			for i, lhs := range n.Lhs {
				rhs := n.Rhs[0]
				if len(n.Rhs) == len(n.Lhs) {
					rhs = n.Rhs[i]
				}
				fn.assign(lhs, rhs)
			}
		case *ast.ValueSpec:
			for i, name := range n.Names {
				if len(n.Values) == len(n.Names) {
					fn.assign(name, n.Values[i])
				} else if len(n.Values) == 1 {
					fn.assign(name, n.Values[0])
				}
			}
		case *ast.RangeStmt:
			if n.Value != nil {
				fn.assign(n.Value, n.X)
			}
		case *ast.CallExpr:
			targets := prog.Targets(r, file, fn.info, n)
			fn.calls[n] = targets
			for _, target := range targets {
				s.callers[target] = append(s.callers[target], site{fn, n})
			}
			fn.indexArguments(n)
		}
		return true
	})
}

// returnedBy lists what a body returns first, without its function literals.
func returnedBy(body *ast.BlockStmt) []ast.Expr {
	var out []ast.Expr
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			if len(n.Results) > 0 {
				out = append(out, n.Results[0])
			}
		}
		return true
	})
	return out
}

func (fn *function) appendText(to, part ast.Expr) {
	if id, ok := ast.Unparen(to).(*ast.Ident); ok {
		if obj := fn.object(id); obj != nil {
			fn.appended[obj] = append(fn.appended[obj], part)
		}
	}
}

// indexArguments records what a call puts into the variables it is given: a
// row its columns, a text builder its parts, any other decoder what it reads.
func (fn *function) indexArguments(call *ast.CallExpr) {
	sel, _ := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if sel != nil && sel.Sel.Name == "WriteString" && len(call.Args) == 1 {
		fn.appendText(sel.X, call.Args[0])
	}
	if len(call.Args) == 1 {
		if inner, ok := ast.Unparen(call.Args[0]).(*ast.CallExpr); ok {
			fn.bound[inner] = call.Args
		}
	}
	row := sel != nil && sel.Sel.Name == "Scan"
	for i, arg := range call.Args {
		ref, ok := ast.Unparen(arg).(*ast.UnaryExpr)
		if !ok || ref.Op != token.AND {
			continue
		}
		if row {
			fn.scanInto(ref.X, scanned{row: sel.X, column: i})
			continue
		}
		for j, other := range call.Args {
			if j != i {
				fn.assign(ref.X, other)
			}
		}
	}
}

func (fn *function) scanInto(to ast.Expr, from scanned) {
	for {
		switch x := ast.Unparen(to).(type) {
		case *ast.SelectorExpr:
			to, from.field = x.X, x.Sel.Name
		case *ast.IndexExpr:
			to = x.X
		case *ast.StarExpr:
			to = x.X
		case *ast.Ident:
			if obj := fn.object(x); obj != nil {
				fn.scanned[obj] = append(fn.scanned[obj], from)
			}
			return
		default:
			return
		}
	}
}

func (fn *function) assign(to, value ast.Expr) {
	for {
		switch x := ast.Unparen(to).(type) {
		case *ast.SelectorExpr:
			to = x.X
		case *ast.IndexExpr:
			to = x.X
		case *ast.StarExpr:
			to = x.X
		case *ast.Ident:
			if obj := fn.object(x); obj != nil {
				fn.values[obj] = append(fn.values[obj], value)
			}
			return
		default:
			return
		}
	}
}

func (fn *function) object(id *ast.Ident) types.Object {
	if obj := fn.info.Defs[id]; obj != nil {
		return obj
	}
	return fn.info.Uses[id]
}

func (s *scanner) query(fn *types.Func) (statement, bool) {
	if fn.Pkg() == nil || fn.Pkg().Path() != dbPackage || !isNamed(receiver(fn), dbPackage, "Queries") {
		return statement{}, false
	}
	st, ok := s.queries[fn.Name()]
	return st, ok
}

func receiver(fn *types.Func) types.Type {
	if recv := fn.Signature().Recv(); recv != nil {
		return recv.Type()
	}
	return nil
}

func isNamed(typ types.Type, pkg, name string) bool {
	if typ == nil {
		return false
	}
	if ptr, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	named, ok := types.Unalias(typ).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == pkg && named.Obj().Name() == name
}

func isTx(typ types.Type) bool      { return isNamed(typ, "database/sql", "Tx") }
func isQueries(typ types.Type) bool { return isNamed(typ, dbPackage, "Queries") }

// record names a struct or map type below its pointers and slices, or is empty.
func record(typ types.Type) string {
	if typ = recordType(typ); typ == nil {
		return ""
	}
	return types.TypeString(typ, nil)
}

func recordType(typ types.Type) types.Type {
	for {
		switch x := types.Unalias(typ).(type) {
		case *types.Pointer:
			typ = x.Elem()
		case *types.Slice:
			typ = x.Elem()
		case *types.Named:
			if _, ok := x.Underlying().(*types.Struct); ok && x.Obj().Pkg() != nil && strings.HasPrefix(x.Obj().Pkg().Path(), module) {
				return x
			}
			if _, ok := x.Underlying().(*types.Map); ok {
				return x
			}
			return nil
		case *types.Map:
			return x
		default:
			return nil
		}
	}
}

// findRecords names the types each table is read into: the row types of its
// queries and what the functions calling them return, then every function
// that hands such a record on.
func (s *scanner) findRecords() {
	add := func(table string, fn *types.Func) bool {
		if s.loads[table] == nil {
			s.loads[table], s.records[table] = map[*types.Func]bool{}, map[string]bool{}
		}
		if s.loads[table][fn] {
			return false
		}
		s.loads[table][fn] = true
		return true
	}
	results := func(fn *types.Func) []string {
		var out []string
		for i := range fn.Signature().Results().Len() {
			if typ := record(fn.Signature().Results().At(i).Type()); typ != "" {
				out = append(out, typ)
			}
		}
		return out
	}
	for _, fn := range s.order {
		for call := range fn.calls {
			for _, run := range s.executes(fn, call) {
				for _, table := range run.reads {
					if handedOut := results(fn.obj); len(handedOut) > 0 && add(table, fn.obj) {
						for _, typ := range handedOut {
							s.records[table][typ] = true
						}
					}
				}
			}
		}
	}
	for table := range s.loads {
		for changed := true; changed; {
			changed = false
			for _, fn := range s.order {
				if s.loads[table][fn.obj] {
					continue
				}
				handsOn := false
				for _, typ := range results(fn.obj) {
					handsOn = handsOn || s.records[table][typ]
				}
				if !handsOn {
					continue
				}
				for _, targets := range fn.calls {
					for _, target := range targets {
						if s.loads[table][target] && add(table, fn.obj) {
							changed = true
						}
					}
				}
			}
		}
	}
}

// carries reports a type that holds a record of the table, itself or in a field.
func (s *scanner) carries(table string, typ types.Type) bool {
	rec := recordType(typ)
	if rec == nil {
		return false
	}
	if s.records[table][record(rec)] {
		return true
	}
	st, ok := rec.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for i := range st.NumFields() {
		if field := record(st.Field(i).Type()); field != "" && s.records[table][field] {
			return true
		}
	}
	return false
}
