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

func TestExecutableEditObligations(t *testing.T) {
	p := New()
	s := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), workspace{}, p, nil)
	defer s.Close()
	capabilities, err := s.EditCapabilities(t.Context())
	testutil.FailErr(t, "edit capabilities", err)
	missing := map[string]bool{}
	for _, lang := range filekind.SupportedLanguages() {
		if _, ok := grammar.Editable[lang]; !ok && lang != "promql" {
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
		tc, known := grammar.Editable[lang]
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
				syn, err := New().Parse(t.Context(), graph.File{Path: tc.Path, Lang: lang}, []byte(tc.Text))
				var details strings.Builder
				for _, n := range syn.Nodes {
					details.WriteString(n.Field + "=" + n.Kind + " ")
				}
				t.Logf("selection projection: %v malformed=%t %s", err, syn.Malformed, details.String())
			}()
			w := workspace{tc.Path: tc.Text}
			src := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), w, New(), nil)
			defer src.Close()
			facts, err := src.Load(t.Context(), []string{"calls"})
			testutil.FailErr(t, "load selections", err)
			defs := map[any]string{}
			for _, d := range facts.Tables["definitions"] {
				defs[d[1]] = d[0].(string)
			}
			req := relation.Intent{RootID: "fixture", SnapshotID: "view", OperationID: "operation", PlanID: "plan"}
			var want []int
			replacement := "fresh"
			if op == "retarget" {
				replacement = "other"
				if len(facts.Tables["calls"]) != 1 {
					t.Fatalf("no unique call: %v", facts.Tables["calls"])
				}
				req.Retarget = []relation.Retarget{{SiteID: facts.Tables["calls"][0][5].(string), ExpectedCalleeID: defs["old"], ReplacementID: defs["other"]}}
				want = []int{strings.LastIndex(tc.Text, "old")}
			} else {
				req.Rename = &relation.Rename{DefinitionID: defs["old"], NewName: "fresh"}
				want = []int{strings.Index(tc.Text, "old")}
				if lang != "json" {
					want = append(want, strings.LastIndex(tc.Text, "old"))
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
			if op == "rename" {
				updated := applyHunks(t, tc.Text, plan.Hunks)
				verifyReloadedTargetIdentity(t, tc.Path, updated, replacement, "other", document, len(want)-1)
				bad := req
				bad.Rename = &relation.Rename{DefinitionID: defs["old"], NewName: "1bad"}
				invalid, err := src.Preview(t.Context(), bad)
				testutil.FailErr(t, "invalid identifier rename", err)
				if invalid.Reason != "unsafe_rename" || len(invalid.Hunks) != 0 {
					t.Fatalf("accepted invalid identifier rename: %+v", invalid)
				}
			}
			stale := req
			stale.SnapshotID = "prior"
			refused, err := src.Preview(t.Context(), stale)
			testutil.FailErr(t, "stale selection", err)
			if refused.Reason != "stale_snapshot" || len(refused.Hunks) != 0 {
				t.Fatalf("accepted stale selection: %+v", refused)
			}
			if op == "retarget" {
				req.Retarget[0].ExpectedCalleeID = defs["other"]
			} else {
				req.Rename.NewName = "other"
			}
			rejected, err := src.Preview(t.Context(), req)
			testutil.FailErr(t, "preview conflict", err)
			if rejected.Reason == "" || len(rejected.Hunks) > 0 || w[tc.Path] != tc.Text {
				t.Fatalf("unsafe proposal %+v", rejected)
			}
		})
	}
	if len(missing) > 0 || p.ParseCount() != 0 {
		t.Fatalf("missing=%v parses=%d", missing, p.ParseCount())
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
			plan, err := s.Preview(t.Context(), relation.Intent{RootID: "fixture", SnapshotID: "view", PlanID: "id", OperationID: "op", Rename: &relation.Rename{DefinitionID: target, NewName: tc.next}})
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
			req := relation.Intent{RootID: "fixture", SnapshotID: "view", OperationID: "rename", PlanID: "review", Rename: &relation.Rename{DefinitionID: target, NewName: "itemTotal"}}
			plan, err := src.Preview(t.Context(), req)
			testutil.FailErr(t, "private selection", err)
			if tc.safe {
				if len(plan.Hunks) != 2 || plan.Hunks[0].Start != strings.Index(preamble, "subtotal") || plan.Hunks[1].Start != strings.LastIndex(preamble, "subtotal") {
					t.Fatalf("missed verified private references: %+v", plan)
				}
			} else if plan.Reason == "" || len(plan.Hunks) != 0 {
				t.Fatalf("unproven operation: %+v", plan)
			}
		})
	}
}
