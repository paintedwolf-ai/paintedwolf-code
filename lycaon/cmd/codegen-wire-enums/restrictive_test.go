package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// For every current value declared restrictive, Effective returns each current
// value as itself and that value for everything else; a retired, unknown or
// untyped restrictive declaration is refused.
func TestRestrictiveVocabularyRendersEffective(t *testing.T) {
	base := rankedFixture()
	var current []string
	for _, value := range base.Values {
		if !value.Retired {
			name, err := base.constName(value)
			testutil.FailErr(t, "const name", err)
			current = append(current, name)
		}
	}
	for _, value := range base.Values {
		e := rankedFixture()
		e.Restrictive = value.ID
		err := e.validateRestrictive()
		if value.Retired {
			if err == nil {
				t.Fatalf("retired restrictive value %q accepted", value.ID)
			}
			continue
		}
		testutil.FailErr(t, "valid restrictive value", err)
		body, err := renderGo(e)
		testutil.FailErr(t, "renderGo", err)
		cases, fallback := effectiveArms(t, body)
		want, err := e.constName(value)
		testutil.FailErr(t, "const name", err)
		if !slices.Equal(cases, current) || fallback != want {
			t.Fatalf("Effective returns itself for %v and %s otherwise, want %v and %s", cases, fallback, current, want)
		}
	}
	for name, mutate := range map[string]func(*EnumDef){
		"undeclared": func(e *EnumDef) { e.Restrictive = "missing" },
		"untyped":    func(e *EnumDef) { e.Restrictive = "open"; e.GoUntyped = true },
		"deprecated": func(e *EnumDef) {
			e.Restrictive = "open"
			e.Values[0].Deprecated, e.Values[0].Successor = true, "fixed"
		},
	} {
		e := rankedFixture()
		mutate(&e)
		if e.validateRestrictive() == nil {
			t.Fatalf("%s restrictive declaration accepted", name)
		}
	}
	plain := rankedFixture()
	body, err := renderGo(plain)
	testutil.FailErr(t, "renderGo", err)
	if cases, _ := effectiveArms(t, body); cases != nil {
		t.Fatal("a vocabulary without a restrictive value rendered Effective")
	}
}

// effectiveArms returns the constants Effective returns unchanged and the one
// it returns otherwise, or nil when the source declares no Effective.
func effectiveArms(t *testing.T, source []byte) ([]string, string) {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "", source, 0)
	testutil.FailErr(t, "parse rendered Go", err)
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Effective" {
			continue
		}
		var cases []string
		for _, stmt := range fn.Body.List[0].(*ast.SwitchStmt).Body.List {
			for _, expr := range stmt.(*ast.CaseClause).List {
				cases = append(cases, expr.(*ast.Ident).Name)
			}
		}
		last := fn.Body.List[len(fn.Body.List)-1].(*ast.ReturnStmt)
		return cases, last.Results[0].(*ast.Ident).Name
	}
	return nil, ""
}
