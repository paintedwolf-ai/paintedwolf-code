package pongoplain

import (
	"slices"
	"testing"

	"github.com/flosch/pongo2/v6"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestExprAtomsPrintAsEvaluableSource(t *testing.T) {
	expr, err := ParseExpression(`a and not (b.c or d == "x") and e|length > 2 and f in g`)
	testutil.FailErr(t, "ParseExpression failed", err)
	var got []string
	for _, atom := range expr.Atoms() {
		got = append(got, atom.Source())
	}
	want := []string{"a", "b.c", `d == "x"`, "e|length > 2", "f in g"}
	if !slices.Equal(got, want) {
		t.Fatalf("atoms = %q, want %q", got, want)
	}
	all := map[string]bool{"a": true, "e|length > 2": true, "f in g": true}
	if !expr.Decide(all) {
		t.Fatal("Decide: a and not (false or false) and true and true should hold")
	}
	all["b.c"] = true
	if expr.Decide(all) {
		t.Fatal("Decide: a true disjunct under not must fail the guard")
	}
}

func TestObservedConditionsRecordEveryAtomPerArm(t *testing.T) {
	tpl, err := Compile(`{% if a and not (b or n == 2) %}x{% elif a %}y{% endif %}`)
	testutil.FailErr(t, "Compile failed", err)
	rec := &BranchRecorder{ObserveConditions: true}
	ActiveBranchRecorder.Store(rec)
	defer ActiveBranchRecorder.Store(nil)
	for _, vars := range []map[string]any{
		{"a": true, "b": false, "n": 2},
		{"a": false, "b": true, "n": 1},
		{"a": true, "b": false, "n": 2},
	} {
		if _, err := ExecuteDetached(tpl, vars); err != nil {
			testutil.FailErr(t, "ExecuteDetached failed", err)
		}
	}
	var ifHit, elifHit *ConditionHit
	for _, hit := range rec.Conditions {
		switch hit.Kind {
		case BranchIf:
			ifHit = hit
		case BranchElif:
			elifHit = hit
		case BranchElse, BranchFor, BranchEmpty:
		}
	}
	if ifHit == nil || elifHit == nil {
		t.Fatalf("conditions = %+v", rec.Conditions)
	}
	if want := []string{"a", "b", "n == 2"}; !slices.Equal(ifHit.Atoms, want) {
		t.Fatalf("if atoms = %q, want %q", ifHit.Atoms, want)
	}
	// The short-circuited atoms of the second render are read anyway.
	wantVectors := []ConditionVector{
		{Atoms: []Truth{True, False, True}, Decision: false, Count: 2},
		{Atoms: []Truth{False, True, False}, Decision: false, Count: 1},
	}
	if len(ifHit.Vectors) != len(wantVectors) {
		t.Fatalf("if vectors = %d, want %d", len(ifHit.Vectors), len(wantVectors))
	}
	for i, v := range ifHit.Vectors {
		if !slices.Equal(v.Atoms, wantVectors[i].Atoms) || v.Decision != wantVectors[i].Decision || v.Count != wantVectors[i].Count {
			t.Fatalf("if vector %d = %+v, want %+v", i, *v, wantVectors[i])
		}
		if !v.Recomposes {
			t.Fatalf("if vector %d has every atom known but does not recompose its decision: %+v", i, *v)
		}
	}
	// The elif arm is only evaluated when the if arm did not win.
	total := 0
	for _, v := range elifHit.Vectors {
		total += v.Count
	}
	if total != 3 {
		t.Fatalf("elif evaluations = %d, want 3", total)
	}
	for id := range rec.Hits {
		if hit := rec.Hits[id]; hit.Template != ifHit.Template {
			t.Fatalf("atom replay recorded a branch in %s", hit.Template)
		}
	}
}

func TestConditionReplayPreservesScopedFactsAndPartition(t *testing.T) {
	arm := conditionArm{source: "amount|add:increment > ceiling and enabled"}
	ctx := &pongo2.ExecutionContext{
		Shared:  pongo2.Context{"amount": 2, "increment": 1, "ceiling": 10, "group": "worker"},
		Public:  pongo2.Context{"increment": 3, "enabled": true},
		Private: pongo2.Context{"ceiling": 4},
	}

	partition := func(scope map[string]any) string { return scope["group"].(string) }
	observed := arm.observe(ctx, true, partition)
	if !slices.Equal(observed.values, []Truth{True, True}) || !observed.recomposes || observed.partition != "worker" {
		t.Fatalf("scoped observation = %+v, want two true atoms in worker partition", observed)
	}

	ctx.Private["invalid-key"] = true
	observed = arm.observe(ctx, true, partition)
	if !slices.Equal(observed.values, []Truth{Unknown, Unknown}) || observed.recomposes || observed.partition != "worker" {
		t.Fatalf("invalid scope observation = %+v, want two unknown atoms in worker partition", observed)
	}
}
