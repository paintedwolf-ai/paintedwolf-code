package wirespec

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAPIStringEnumsAreFoundHoweverTheyAreWritten(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", `package fixture

type Mixed string

const (
	Primary   Mixed = "primary"
	Converted       = Mixed("converted")
	Escaped   Mixed = "a\tb"
	Raw       Mixed = `+"`raw`"+`
	Repeated        = Primary
	Omitted   Mixed = ""
)

type Inferred string

const OnlyInferred = Inferred("only")

type Empty string

const NoValue Empty = ""

const untyped = "untyped"
`, 0)
	testutil.FailErr(t, "parse fixture", err)
	pkg, err := (&types.Config{}).Check("fixture", fset, []*ast.File{file}, nil)
	testutil.FailErr(t, "type-check fixture", err)

	got := map[string][]string{}
	VisitAPIStringEnums(pkg, func(name, value string, pos token.Pos) {
		if !pos.IsValid() {
			t.Errorf("%s value %q has no position", name, value)
		}
		got[name] = append(got[name], value)
	})
	for name := range got {
		slices.Sort(got[name])
	}
	want := map[string][]string{
		"Mixed":    {"a\tb", "converted", "primary", "primary", "raw"},
		"Inferred": {"only"},
	}
	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("enums = %q, want %q", got, want)
	}
}
