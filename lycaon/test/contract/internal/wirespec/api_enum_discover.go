package wirespec

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"

	"golang.org/x/tools/go/packages"
)

// EnumConst records one package-level constant declaration of a named string
// type along with its decoded value and source position.
type EnumConst struct {
	Name  string
	Value string
	Pos   token.Pos
}

// StringEnum records all package-level constants of one named string type.
// Members holds non-empty wire values (preserving alias occurrences and
// locations); Omitted holds empty-string sentinels naming an omitted field.
type StringEnum struct {
	TypeName string
	Members  []EnumConst
	Omitted  []EnumConst
}

// DistinctValues returns the sorted set of distinct non-empty wire values.
func (e StringEnum) DistinctValues() []string {
	seen := make(map[string]bool, len(e.Members))
	out := make([]string, 0, len(e.Members))
	for _, member := range e.Members {
		if seen[member.Value] {
			continue
		}
		seen[member.Value] = true
		out = append(out, member.Value)
	}
	sort.Strings(out)
	return out
}

// DiscoverAPIStringEnums type-checks lycaon/pkg/api in a checkout and returns
// the distinct non-empty wire values of each declared string enum.
func DiscoverAPIStringEnums(repoRoot string) (map[string][]string, error) {
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedTypes,
		Dir:  filepath.Join(repoRoot, "lycaon"),
	}
	pkgs, err := packages.Load(cfg, "./pkg/api")
	if err != nil {
		return nil, fmt.Errorf("load lycaon/pkg/api: %w", err)
	}
	if len(pkgs) != 1 {
		return nil, fmt.Errorf("expected 1 package for lycaon/pkg/api, got %d", len(pkgs))
	}
	if len(pkgs[0].Errors) > 0 {
		return nil, fmt.Errorf("type-check lycaon/pkg/api: %v", pkgs[0].Errors[0])
	}
	if pkgs[0].Types == nil {
		return nil, fmt.Errorf("lycaon/pkg/api produced no type information")
	}
	typed := TypedAPIStringEnums(pkgs[0].Types)
	values := make(map[string][]string, len(typed))
	for name, enum := range typed {
		values[name] = enum.DistinctValues()
	}
	return values, nil
}

// TypedAPIStringEnums discovers every named string type in pkg that declares
// at least one non-empty package-level string constant, including inferred,
// converted, escaped, raw, and aliased declarations.
func TypedAPIStringEnums(pkg *types.Package) map[string]StringEnum {
	enums := make(map[string]*StringEnum)
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		c, ok := scope.Lookup(name).(*types.Const)
		if !ok || c.Val() == nil || c.Val().Kind() != constant.String {
			continue
		}
		named, ok := types.Unalias(c.Type()).(*types.Named)
		if !ok || named.Obj().Pkg() != pkg {
			continue
		}
		basic, ok := named.Underlying().(*types.Basic)
		if !ok || basic.Kind() != types.String {
			continue
		}
		typeName := named.Obj().Name()
		entry := enums[typeName]
		if entry == nil {
			entry = &StringEnum{TypeName: typeName}
			enums[typeName] = entry
		}
		member := EnumConst{
			Name:  name,
			Value: constant.StringVal(c.Val()),
			Pos:   c.Pos(),
		}
		// A zero-value constant names an omitted field, not a wire value.
		if member.Value == "" {
			entry.Omitted = append(entry.Omitted, member)
			continue
		}
		entry.Members = append(entry.Members, member)
	}

	out := make(map[string]StringEnum, len(enums))
	for typeName, entry := range enums {
		if len(entry.Members) == 0 {
			continue
		}
		sort.Slice(entry.Members, func(i, j int) bool {
			if entry.Members[i].Value != entry.Members[j].Value {
				return entry.Members[i].Value < entry.Members[j].Value
			}
			return entry.Members[i].Name < entry.Members[j].Name
		})
		sort.Slice(entry.Omitted, func(i, j int) bool {
			return entry.Omitted[i].Name < entry.Omitted[j].Name
		})
		out[typeName] = *entry
	}
	return out
}

func GoEnumValues[T ~string](values ...T) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = string(v)
	}
	return out
}
