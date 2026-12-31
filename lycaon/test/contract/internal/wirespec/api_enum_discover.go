package wirespec

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"

	"golang.org/x/tools/go/packages"
)

// DiscoverAPIStringEnums type-checks lycaon/pkg/api in a checkout and returns
// the distinct values of its string enums.
func DiscoverAPIStringEnums(repoRoot string) (map[string][]string, error) {
	pkgs, err := packages.Load(&packages.Config{
		Mode: packages.NeedName | packages.NeedTypes,
		Dir:  filepath.Join(repoRoot, "lycaon"),
	}, "./pkg/api")
	if err != nil {
		return nil, fmt.Errorf("load lycaon/pkg/api: %w", err)
	}
	if len(pkgs) != 1 {
		return nil, fmt.Errorf("load lycaon/pkg/api: %d packages, want 1", len(pkgs))
	}
	if len(pkgs[0].Errors) > 0 {
		return nil, fmt.Errorf("type-check lycaon/pkg/api: %w", pkgs[0].Errors[0])
	}
	values := make(map[string][]string)
	VisitAPIStringEnums(pkgs[0].Types, func(name, value string, _ token.Pos) {
		values[name] = append(values[name], value)
	})
	for name := range values {
		slices.Sort(values[name])
		values[name] = slices.Compact(values[name])
	}
	return values, nil
}

// VisitAPIStringEnums visits the wire value of every package-level constant
// whose type is a string type of pkg, however the constant is written. A value
// declared twice is visited twice.
func VisitAPIStringEnums(pkg *types.Package, visit func(name, value string, pos token.Pos)) {
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		c, ok := scope.Lookup(name).(*types.Const)
		if !ok || c.Val().Kind() != constant.String {
			continue
		}
		named, ok := types.Unalias(c.Type()).(*types.Named)
		if !ok || named.Obj().Pkg() != pkg {
			continue
		}
		// A zero-value constant names an omitted field, not a wire value.
		if value := constant.StringVal(c.Val()); value != "" {
			visit(named.Obj().Name(), value, c.Pos())
		}
	}
}

func GoEnumValues[T ~string](values ...T) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = string(v)
	}
	return out
}
