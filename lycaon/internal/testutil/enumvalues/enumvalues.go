// Package enumvalues enumerates typed string or integer constants for catalog tests.
package enumvalues

import (
	"cmp"
	"fmt"
	"go/constant"
	"go/types"
	"reflect"
	"slices"

	"golang.org/x/tools/go/packages"
)

// Of returns the values of T's package-level constants in declaration order.
func Of[T ~string | ~int]() ([]T, error) {
	typ := reflect.TypeFor[T]()
	pkgs, err := packages.Load(&packages.Config{Mode: packages.LoadSyntax}, typ.PkgPath())
	if err != nil {
		return nil, err
	}
	if len(pkgs) != 1 {
		return nil, fmt.Errorf("loading %s returned %d packages", typ.PkgPath(), len(pkgs))
	}
	pkg := pkgs[0]
	if len(pkg.Errors) != 0 {
		return nil, fmt.Errorf("loading %s: %w", typ.PkgPath(), pkg.Errors[0])
	}
	scope := pkg.Types.Scope()
	decl, ok := scope.Lookup(typ.Name()).(*types.TypeName)
	if !ok {
		return nil, fmt.Errorf("no type declaration for %s", typ)
	}
	var constants []*types.Const
	for _, name := range scope.Names() {
		c, ok := scope.Lookup(name).(*types.Const)
		if ok && types.Identical(c.Type(), decl.Type()) {
			constants = append(constants, c)
		}
	}
	if len(constants) == 0 {
		return nil, fmt.Errorf("no constants declared for %s", typ)
	}
	slices.SortFunc(constants, func(a, b *types.Const) int { return cmp.Compare(a.Pos(), b.Pos()) })
	values := make([]T, len(constants))
	for i, c := range constants {
		dst := reflect.ValueOf(&values[i]).Elem()
		switch dst.Kind() {
		case reflect.String:
			dst.SetString(constant.StringVal(c.Val()))
		case reflect.Int:
			v, ok := constant.Int64Val(c.Val())
			if !ok {
				return nil, fmt.Errorf("constant %s is not an int64", c.Name())
			}
			dst.SetInt(v)
		default:
			return nil, fmt.Errorf("constants of %s are neither text nor int", typ)
		}
	}
	return values, nil
}
