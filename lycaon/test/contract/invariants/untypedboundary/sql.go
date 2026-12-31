package untypedboundary

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// sqlArgumentsAreDriverValues: every argument bound into a SQL statement is a
// value database/sql's default parameter converter accepts, and everything a
// row is scanned into is a destination its Scan fills. The boundary is
// every database/sql function taking ...any, every interface method *sql.DB
// satisfies with that signature, and every module function that forwards its
// own ...any parameter to one of those.
func sqlArgumentsAreDriverValues(r *invariants.Run) {
	funcs := functions(r)
	sqlDB := lookupSQLDB(r)
	if sqlDB == nil {
		r.Fatalf("no production package imports database/sql")
	}
	seed := func(fn *types.Func) *sqlUse {
		if fn == nil || fn.Pkg() == nil {
			return nil
		}
		sig := fn.Type().(*types.Signature)
		if !variadicAny(sig) {
			return nil
		}
		if fn.Pkg().Path() == "database/sql" {
			if fn.Name() == "Scan" {
				return scanUse
			}
			return bindUse
		}
		if sig.Recv() == nil || !types.IsInterface(sig.Recv().Type()) {
			return nil
		}
		method, _, _ := types.LookupFieldOrMethod(types.NewPointer(sqlDB), true, nil, fn.Name())
		dbFn, ok := method.(*types.Func)
		if ok && dbFn.Pkg().Path() == "database/sql" && types.Identical(dbFn.Type().(*types.Signature).Params(), sig.Params()) {
			return bindUse
		}
		return nil
	}
	boundary := map[*types.Func]*sqlUse{}
	useOf := func(fn *types.Func) *sqlUse {
		fn = origin(fn)
		if fn == nil {
			return nil
		}
		if use := boundary[fn]; use != nil {
			return use
		}
		return seed(fn)
	}
	for changed := true; changed; {
		changed = false
		for obj, site := range funcs {
			sig := obj.Type().(*types.Signature)
			if boundary[obj] != nil || !variadicAny(sig) {
				continue
			}
			rest := sig.Params().At(sig.Params().Len() - 1)
			ast.Inspect(site.decl.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || !call.Ellipsis.IsValid() || boundary[obj] != nil {
					return true
				}
				if paramObject(site.pkg, call.Args[len(call.Args)-1]) == rest {
					boundary[obj] = useOf(site.calledFunction(call))
					changed = changed || boundary[obj] != nil
				}
				return true
			})
		}
	}
	calls := 0
	for _, site := range funcs {
		ast.Inspect(site.decl.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn := site.calledFunction(call)
			use := useOf(fn)
			if use == nil {
				return true
			}
			calls++
			fixed := fn.Type().(*types.Signature).Params().Len() - 1
			if call.Ellipsis.IsValid() {
				if slice, ok := site.pkg.Info.TypeOf(call.Args[len(call.Args)-1]).Underlying().(*types.Slice); ok && !use.accepts(slice.Elem()) {
					r.ReportAt(call.Args[len(call.Args)-1].Pos(), invariants.ID{Call: "check", Finding: "violation", Key: site.file.Site(call.Pos())}, "%s %s elements of type %s, which the SQL driver cannot convert; %s", fn.FullName(), use.verb, slice.Elem(), use.repair)
				}
				return true
			}
			for _, arg := range call.Args[min(fixed, len(call.Args)):] {
				if t := site.pkg.Info.TypeOf(arg); t != nil && !use.accepts(t) {
					r.ReportAt(arg.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: site.file.Site(arg.Pos())}, "%s %s a %s, which the SQL driver cannot convert; %s", fn.FullName(), use.verb, t, use.repair)
				}
			}
			return true
		})
	}
	r.Expect(calls, "calls binding SQL arguments")
}

// sqlUse is what a boundary does with its arguments and which types it takes.
type sqlUse struct {
	accepts      func(types.Type) bool
	verb, repair string
}

var (
	bindUse = &sqlUse{driverValue, "binds", "convert it to its stored basic value"}
	scanUse = &sqlUse{scanDestination, "scans into", "scan into a pointer to its stored basic value or a sql.Scanner"}
)

// scanDestination reports a type that Scan can fill: a sql.Scanner, a pointer
// to a driver value, or an interface whose dynamic value Scan sees at run time.
func scanDestination(t types.Type) bool {
	if types.IsInterface(t) || scanner(t) {
		return true
	}
	ptr, ok := t.Underlying().(*types.Pointer)
	return ok && driverValue(ptr.Elem())
}

// scanner reports a type with database/sql's Scan(any) error.
func scanner(t types.Type) bool {
	obj, _, _ := types.LookupFieldOrMethod(t, false, nil, "Scan")
	fn, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	sig := fn.Signature()
	return !sig.Variadic() && sig.Params().Len() == 1 && types.Identical(sig.Params().At(0).Type().Underlying(), types.NewInterfaceType(nil, nil)) &&
		sig.Results().Len() == 1 && types.Identical(sig.Results().At(0).Type(), types.Universe.Lookup("error").Type())
}

// lookupSQLDB returns database/sql.DB from the typed program's imports.
func lookupSQLDB(r *invariants.Run) types.Type {
	for _, pkg := range r.TypedPackages(productionDirs...) {
		for _, imp := range pkg.Types.Imports() {
			if imp.Path() == "database/sql" {
				if obj, ok := imp.Scope().Lookup("DB").(*types.TypeName); ok {
					return obj.Type()
				}
			}
		}
	}
	return nil
}

// driverValue reports a type database/sql's default parameter converter
// accepts: a driver.Valuer, a value of a basic non-complex kind, []byte,
// time.Time, a pointer to one of those, or an interface whose dynamic value
// the converter sees at run time.
func driverValue(t types.Type) bool {
	if types.IsInterface(t) {
		return true
	}
	if valuer(t) {
		return true
	}
	if named, ok := t.(*types.Named); ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "time" && named.Obj().Name() == "Time" {
		return true
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Info()&types.IsComplex == 0 && u.Kind() != types.UnsafePointer && u.Kind() != types.Invalid
	case *types.Pointer:
		return driverValue(u.Elem())
	case *types.Slice:
		b, ok := u.Elem().Underlying().(*types.Basic)
		return ok && b.Kind() == types.Byte
	}
	return false
}

// valuer reports a type with database/sql/driver's Value() (driver.Value, error).
// addressable is false so a pointer-receiver Value() method does not count for a plain value.
func valuer(t types.Type) bool {
	obj, _, _ := types.LookupFieldOrMethod(t, false, nil, "Value")
	fn, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	sig := fn.Type().(*types.Signature)
	if sig.Params().Len() != 0 || sig.Results().Len() != 2 {
		return false
	}
	named, ok := sig.Results().At(0).Type().(*types.Alias)
	if ok {
		return named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "database/sql/driver"
	}
	n, ok := sig.Results().At(0).Type().(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "database/sql/driver"
}
