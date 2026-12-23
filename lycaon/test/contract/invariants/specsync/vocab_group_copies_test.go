package specsync

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestDeclaredGroupCopiesByTypeAndReceiver(t *testing.T) {
	const source = `package fixture
type State string
type Other string
type Alias = State
type Row struct{ State Alias }
const (A State = "a"; B State = "b"; C State = "c")
var one, two Row
var other Other
var ptr *State
func read() State { return A }
var (
	direct = one.State == A || B == one.State
	cast = State(other) == B || State(other) == A
	indirect = *ptr == A || *ptr == B
	calls = read() == A || read() == B
	inverse = one.State != B && one.State != A
	partial = one.State == A || one.State == C
	extended = (one.State == A || one.State == B) || one.State == C
	distinct = one.State == A || two.State == B
	unrelated = other == "a" || other == "b"
	flags = map[Alias]bool{B: true, A: true, C: false}
	set = map[State]struct{}{A: {}, B: {}}
	subset = map[State]bool{B: false, A: true}
	labels = map[State]string{A: "a", B: "b"}
)`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", source, 0)
	contractcheck.FailErr(t, "parse Go source file", err)
	info := &types.Info{
		Uses:  map[*ast.Ident]types.Object{},
		Types: map[ast.Expr]types.TypeAndValue{},
	}
	pkg, err := new(types.Config).Check("fixture", fset, []*ast.File{file}, info)
	contractcheck.FailErr(t, "type-check fixture", err)
	groups := goVocabGroups{pkg.Scope().Lookup("State").Type(): {"Pair": {"a", "b"}, "Alternate": {"a", "b"}}}
	got := map[string]int{}
	ast.PreorderStack(file, nil, func(n ast.Node, parents []ast.Node) bool {
		report := func(_ token.Pos, _ types.Type, matches []string) {
			if !slices.Equal(matches, []string{"IsAlternate", "IsPair"}) {
				t.Errorf("ambiguous groups %v", matches)
			}
			for _, parent := range parents {
				if spec, ok := parent.(*ast.ValueSpec); ok {
					got[spec.Names[0].Name]++
				}
			}
		}
		groups.checkNode(info, n, parents, report)
		return true
	})
	want := map[string]int{"direct": 1, "inverse": 1, "flags": 1, "set": 1, "cast": 1, "indirect": 1}
	if !maps.Equal(got, want) {
		t.Errorf("group copies: %v", got)
	}
}
