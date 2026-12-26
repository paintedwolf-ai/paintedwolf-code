package sourceparse

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

var editable = grammar.Editable

func TestExecutableEditObligations(t *testing.T) {
	ctx, parses := countParses(t.Context())
	s := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), workspace{}, New(), nil)
	defer s.Close()
	capabilities, err := s.EditCapabilities(ctx)
	testutil.FailErr(t, "edit capabilities", err)
	missing := map[string]bool{}
	for _, lang := range filekind.SupportedLanguages() {
		if _, ok := editable[lang]; !ok && lang != "promql" {
			t.Errorf("no independently selected edit obligation for %s", lang)
		}
	}
	for _, lang := range filekind.SupportedLanguages() {
		for _, op := range []string{"rename", "references", "retarget"} {
			missing[lang+"/"+op] = true
		}
	}
	for _, row := range capabilities {
		lang, op := row[0].(string), row[2].(string)
		name := lang + "/" + op
		if !missing[name] || row[1] == "" || row[4] == "" {
			t.Fatalf("unaccounted capability %v", row)
		}
		delete(missing, name)
		tc, known := editable[lang]
		applies := row[3] == "partial" || row[3] == "supported"
		document := slices.Contains([]string{"yaml", "html", "hcl", "json", "dockerfile", "proto", "xml"}, lang)
		expected := known && !(document && op == "retarget") && !(lang == "json" && op == "references")
		if applies != expected {
			t.Errorf("unevidenced or missing implementation: %+v", row)
		}
		if !applies {
			continue
		}
		t.Run(name, func(t *testing.T) {
			defer func() {
				if !t.Failed() {
					return
				}
				syn, err := New().Parse(t.Context(), graph.File{Path: tc.Path, Lang: lang}, []byte(tc.Source))
				var details strings.Builder
				for _, n := range syn.Nodes {
					details.WriteString(n.Field + "=" + n.Kind + " ")
				}
				t.Logf("selection projection: %v malformed=%t %s", err, syn.Malformed, details.String())
			}()
			w := workspace{tc.Path: tc.Source}
			src := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), w, New(), nil)
			defer src.Close()
			facts, err := src.Load(t.Context(), []string{"calls"})
			testutil.FailErr(t, "load selections", err)
			defs := map[any]string{}
			for _, d := range facts.Tables["definitions"] {
				defs[d[1]] = d[0].(string)
			}
			req := relation.Intent{RootID: "fixture", SnapshotID: "view", OperationID: "operation", PlanID: "plan", SourceDigests: w.digests(t)}
			var want []int
			replacement := "fresh"
			if op == "retarget" {
				replacement = "other"
				if len(facts.Tables["calls"]) != 1 {
					t.Fatalf("no unique call: %v", facts.Tables["calls"])
				}
				req.Retarget = []relation.Retarget{{SiteID: facts.Tables["calls"][0][5].(string), ExpectedCalleeID: defs["old"], ReplacementID: defs["other"]}}
				want = []int{strings.LastIndex(tc.Source, "old")}
			} else {
				req.Rename = []relation.Rename{{DefinitionID: defs["old"], NewName: "fresh"}}
				want = []int{strings.Index(tc.Source, "old")}
				if lang != "json" {
					want = append(want, strings.LastIndex(tc.Source, "old"))
				}
			}
			plan, err := src.Preview(t.Context(), req)
			testutil.FailErr(t, "preview", err)
			if len(plan.Hunks) != len(want) || plan.Reason != "" {
				t.Fatalf("unsafe or missing edits: %+v defs=%v diagnostics=%v", plan, defs, facts.Tables["diagnostics"])
			}
			for i, h := range plan.Hunks {
				if h.Path != tc.Path || h.Start != want[i] || h.Original != "old" || h.Replacement != replacement {
					t.Errorf("wrong edit %v", h)
				}
			}
			checkSQLSelection(t, w, op, document, plan.Hunks)
			stale := req
			stale.SourceDigests = map[string]string{tc.Path: "prior"}
			refused, err := src.Preview(t.Context(), stale)
			testutil.FailErr(t, "stale selection", err)
			if refused.Reason != relation.ReasonStaleSnapshot || len(refused.Hunks) != 0 {
				t.Fatalf("accepted stale selection: %+v", refused)
			}
			if op == "retarget" {
				req.Retarget[0].ExpectedCalleeID = defs["other"]
			} else {
				req.Rename[0].NewName = "other"
			}
			rejected, err := src.Preview(t.Context(), req)
			testutil.FailErr(t, "preview conflict", err)
			if rejected.Reason == "" || len(rejected.Hunks) > 0 || w[tc.Path] != tc.Source {
				t.Fatalf("unsafe proposal %+v", rejected)
			}
		})
	}
	if len(missing) > 0 || parses.Load() != 0 {
		t.Fatalf("missing=%v parses=%d", missing, parses.Load())
	}
}

func TestRenameRefusesUnownedReferences(t *testing.T) {
	for _, tc := range []struct{ name, path, source, next string }{
		{"function value", "a.py", "def old(): return 1\ncallback=old\n", "fresh"},
		{"reserved word", "a.py", "def old(): return 1\n", "class"},
		{"generated file", "a.py", "# @generated\ndef old(): return 1\n", "fresh"},
		{"visibility change", "a.go", "package a\nfunc old() int{return 1}\n", "Exported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := workspace{tc.path: tc.source}
			s := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), w, New(), nil)
			defer s.Close()
			snap, err := s.Load(t.Context(), []string{"definitions"})
			testutil.FailErr(t, "source definitions", err)
			var target string
			for _, d := range snap.Tables["definitions"] {
				if d[1] == "old" {
					target = d[0].(string)
				}
			}
			plan, err := s.Preview(t.Context(), relation.Intent{RootID: "fixture", SnapshotID: "view", PlanID: "id", OperationID: "op", SourceDigests: w.digests(t), Rename: []relation.Rename{{DefinitionID: target, NewName: tc.next}}})
			testutil.FailErr(t, "preview invalid rename", err)
			if target == "" || plan.Reason == "" || len(plan.Hunks) > 0 {
				t.Errorf("unsafe rename: %+v %+v", tc, plan)
			}
		})
	}
}

func TestClosedPrivateBindingAgainstOtherWork(t *testing.T) {
	const preamble = `import java.util.List;

class Pricing {
    // An unrelated unresolved library does not read our private method.
    int size(List<String> items) { return items.size(); }

    private static int subtotal(int units) { return units * 10; }
    int invoice(int units) { return subtotal(units); }
`
	for _, tc := range []struct {
		name, extra string
		safe        bool
	}{
		{"ordinary code", "", true},
		{"reference", "java.util.function.IntUnaryOperator map = Pricing::subtotal;", false},
		{"shadow", "int run(int subtotal) { return subtotal; }", false},
		{"overload", "private static int subtotal() { return 10; }", false},
		{"reflective lookup", `void run() { Pricing.class.getDeclaredMethod("subtotal"); }`, false},
		{"incomplete method", "int run( { return 0; }", false},
		// Only the edited project shows that the new name is one a lookup could say.
		{"new name in text", `String label() { return "itemTotal: "; }`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := workspace{"Pricing.java": preamble + tc.extra + "\n}\n"}
			src := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), w, New(), nil)
			defer src.Close()
			facts, err := src.Load(t.Context(), []string{"definitions"})
			testutil.FailErr(t, "definitions", err)
			var target string
			for _, def := range facts.Tables["definitions"] {
				if def[1] == "subtotal" {
					target = def[0].(string)
					break
				}
			}
			req := relation.Intent{RootID: "fixture", SnapshotID: "view", OperationID: "rename", PlanID: "review", SourceDigests: w.digests(t), Rename: []relation.Rename{{DefinitionID: target, NewName: "itemTotal"}}}
			plan, err := src.Preview(t.Context(), req)
			testutil.FailErr(t, "private selection", err)
			if tc.safe {
				if len(plan.Hunks) != 2 || plan.Hunks[0].Start != strings.Index(preamble, "subtotal") || plan.Hunks[1].Start != strings.LastIndex(preamble, "subtotal") {
					t.Fatalf("missed verified private references: %+v", plan)
				}
			} else if plan.Reason == "" || len(plan.Hunks) != 0 {
				t.Fatalf("unproven operation: %+v", plan)
			} else if (tc.name == "new name in text") != (plan.Reason == "incomplete_recheck") {
				t.Fatalf("refused by the wrong reading: %+v", plan)
			}
		})
	}
}

func applyHunksToSource(source string, hunks []relation.Hunk) string {
	sorted := slices.Clone(hunks)
	slices.SortFunc(sorted, func(a, b relation.Hunk) int { return b.Start - a.Start })
	out := source
	for _, h := range sorted {
		out = out[:h.Start] + h.Replacement + out[h.End:]
	}
	return out
}

func TestRenamePairSameAnswerInBatchAndSequentialAcrossLanguages(t *testing.T) {
	ctx := t.Context()
	s := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), workspace{}, New(), nil)
	defer s.Close()
	capabilities, err := s.EditCapabilities(ctx)
	testutil.FailErr(t, "edit capabilities", err)

	checked := 0
	for _, row := range capabilities {
		lang, op := row[0].(string), row[2].(string)
		if op != "rename" || (row[3] != "partial" && row[3] != "supported") {
			continue
		}
		tc, ok := editable[lang]
		if !ok {
			t.Fatalf("missing editable fixture for rename-capable language %s", lang)
		}
		checked++
		t.Run(lang, func(t *testing.T) {
			w := workspace{tc.Path: tc.Source}
			src := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), w, New(), nil)
			defer src.Close()
			facts, err := src.Load(t.Context(), []string{"definitions"})
			testutil.FailErr(t, "load definitions", err)
			defs := map[any]string{}
			for _, d := range facts.Tables["definitions"] {
				defs[d[1]] = d[0].(string)
			}
			idOld, idOther := defs["old"], defs["other"]
			if idOld == "" || idOther == "" {
				t.Fatalf("fixture for %s lacks old/other definitions: %v", lang, defs)
			}

			// Batch request: rename old -> freshItem, other -> freshitem.
			batchReq := relation.Intent{
				RootID: "fixture", SnapshotID: "view", OperationID: "op-batch", PlanID: "plan-batch",
				SourceDigests: w.digests(t),
				Rename: []relation.Rename{
					{DefinitionID: idOld, NewName: "freshItem"},
					{DefinitionID: idOther, NewName: "freshitem"},
				},
			}
			batchPlan, err := src.Preview(t.Context(), batchReq)
			testutil.FailErr(t, "batch preview", err)
			batchAllowed := batchPlan.Reason == ""

			// Sequential requests: first old -> freshItem, apply, then other -> freshitem.
			step1Req := relation.Intent{
				RootID: "fixture", SnapshotID: "view", OperationID: "op-1", PlanID: "plan-1",
				SourceDigests: w.digests(t),
				Rename:        []relation.Rename{{DefinitionID: idOld, NewName: "freshItem"}},
			}
			step1Plan, err := src.Preview(t.Context(), step1Req)
			testutil.FailErr(t, "step1 preview", err)
			if step1Plan.Reason != "" || len(step1Plan.Hunks) == 0 {
				t.Fatalf("step1 failed unexpectedly: %+v", step1Plan)
			}
			w2 := workspace{tc.Path: applyHunksToSource(tc.Source, step1Plan.Hunks)}
			src2 := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), w2, New(), nil)
			defer src2.Close()
			facts2, err := src2.Load(t.Context(), []string{"definitions"})
			testutil.FailErr(t, "load definitions after step1", err)
			defs2 := map[any]string{}
			for _, d := range facts2.Tables["definitions"] {
				defs2[d[1]] = d[0].(string)
			}
			step2Req := relation.Intent{
				RootID: "fixture", SnapshotID: "view", OperationID: "op-2", PlanID: "plan-2",
				SourceDigests: w2.digests(t),
				Rename:        []relation.Rename{{DefinitionID: defs2["other"], NewName: "freshitem"}},
			}
			step2Plan, err := src2.Preview(t.Context(), step2Req)
			testutil.FailErr(t, "step2 preview", err)
			seqAllowed := step2Plan.Reason == ""

			if batchAllowed != seqAllowed {
				t.Fatalf("%s: batch allowed=%v (reason=%q targets=%v) != sequential allowed=%v (reason=%q)",
					lang, batchAllowed, batchPlan.Reason, batchPlan.Targets, seqAllowed, step2Plan.Reason)
			}
			if !batchAllowed {
				if !slices.Contains(batchPlan.Targets, idOld) || !slices.Contains(batchPlan.Targets, idOther) {
					t.Fatalf("%s: refused batch targets = %v, want both %q and %q named", lang, batchPlan.Targets, idOld, idOther)
				}
			}
		})
	}
	if checked == 0 {
		t.Fatal("expected at least one rename-capable language")
	}
}
