package wirespec

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"testing"
)

func typeCheckEnumFixture(t *testing.T, src string) (*types.Package, *token.FileSet) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", src, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	conf := types.Config{}
	pkg, err := conf.Check("fixture", fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatalf("type-check fixture: %v", err)
	}
	return pkg, fset
}

func TestTypedAPIStringEnumsCoversConvertedEscapedAliasedOmittedAndInferredOnly(t *testing.T) {
	src := `package fixture

type MixedEnum string

const (
	MixedPrimary   MixedEnum = "primary"
	MixedConverted           = MixedEnum("converted")
	MixedExplicitConv MixedEnum = MixedEnum("explicit_conv")
	MixedEscaped   MixedEnum = "a\tb"
	MixedRaw       MixedEnum = ` + "`raw_val`" + `
	MixedAlias     MixedEnum = MixedPrimary
	MixedAliasInferred       = MixedPrimary
	MixedEmpty     MixedEnum = ""
)

type OnlyInferred string

const (
	OnlyInferredA = OnlyInferred("alpha")
	OnlyInferredB = OnlyInferred("beta")
)

type OnlyEmpty string

const (
	OnlyEmptyNone OnlyEmpty = ""
)
`
	pkg, fset := typeCheckEnumFixture(t, src)
	enums := TypedAPIStringEnums(pkg)

	mixed, ok := enums["MixedEnum"]
	if !ok {
		t.Fatalf("expected MixedEnum in discovered enums, got %v", enums)
	}
	wantDistinct := []string{"a\tb", "converted", "explicit_conv", "primary", "raw_val"}
	if got := mixed.DistinctValues(); !slices.Equal(got, wantDistinct) {
		t.Fatalf("MixedEnum distinct values = %q, want %q", got, wantDistinct)
	}

	// Alias occurrences and distinct source locations are preserved in Members.
	var primaryConsts []EnumConst
	for _, m := range mixed.Members {
		if m.Value == "primary" {
			primaryConsts = append(primaryConsts, m)
		}
	}
	if len(primaryConsts) != 3 {
		t.Fatalf("expected 3 declarations for value %q (primary + 2 aliases), got %d: %+v", "primary", len(primaryConsts), primaryConsts)
	}
	lines := map[int]bool{}
	for _, c := range primaryConsts {
		if !c.Pos.IsValid() {
			t.Fatalf("constant %s missing valid source position", c.Name)
		}
		lines[fset.Position(c.Pos).Line] = true
	}
	if len(lines) != 3 {
		t.Fatalf("expected 3 distinct source lines for primary + aliases, got %v", lines)
	}

	// Omitted empty sentinel is tracked explicitly, not emitted as a wire value.
	if len(mixed.Omitted) != 1 || mixed.Omitted[0].Name != "MixedEmpty" || mixed.Omitted[0].Value != "" {
		t.Fatalf("MixedEnum omitted = %+v, want [MixedEmpty=\"\"]", mixed.Omitted)
	}

	// Domain composed solely of inferred/converted members is discovered.
	inferredOnly, ok := enums["OnlyInferred"]
	if !ok {
		t.Fatalf("expected OnlyInferred domain composed solely of inferred members")
	}
	if got := inferredOnly.DistinctValues(); !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Fatalf("OnlyInferred values = %q, want [alpha beta]", got)
	}

	// Domain with only an empty sentinel has no wire values.
	if _, ok := enums["OnlyEmpty"]; ok {
		t.Fatalf("OnlyEmpty with no non-empty values should not appear as a wire enum")
	}
}
