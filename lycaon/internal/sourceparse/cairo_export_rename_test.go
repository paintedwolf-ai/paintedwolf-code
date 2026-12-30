package sourceparse

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCairoNamedImportRenamePathsAndDecoys(t *testing.T) {
	cases := []struct {
		name         string
		files        workspace
		provider     string
		caller       string
		decoy        string
		alias        string
		wantImport   string
		wantCallText string
	}{
		{
			name:     "crate-path-with-decoy",
			provider: "src/b.cairo",
			caller:   "src/sub/m.cairo",
			decoy:    "src/decoy.cairo",
			files: workspace{
				"src/lib.cairo":   "mod b;\nmod sub;\nmod decoy;\n",
				"src/b.cairo":     "pub fn f() -> felt252 { 1 }\n",
				"src/sub/m.cairo": "use crate::b::f;\nfn g() -> felt252 { f() }\nfn keep() -> felt252 { 2 }\n",
				"src/decoy.cairo": "// f()\nconst S: felt252 = 'f';\nfn other() -> felt252 { 9 }\nfn h() -> felt252 { other() }\n",
			},
			wantImport:   "use crate::b::fresh;",
			wantCallText: "fresh()",
		},
		{
			name:     "super-path-alias-with-decoy",
			provider: "src/b.cairo",
			caller:   "src/m.cairo",
			decoy:    "src/decoy.cairo",
			alias:    "local_f",
			files: workspace{
				"src/lib.cairo":   "mod b;\nmod m;\nmod decoy;\n",
				"src/b.cairo":     "pub fn f() -> felt252 { 1 }\n",
				"src/m.cairo":     "use super::b::f as local_f;\nfn g() -> felt252 { local_f() }\nfn keep() -> felt252 { 2 }\n",
				"src/decoy.cairo": "// f()\nconst S: felt252 = 'f';\nfn other() -> felt252 { 9 }\nfn h() -> felt252 { other() }\n",
			},
			wantImport:   "use super::b::fresh as local_f;",
			wantCallText: "local_f()",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireWellFormed(t, tc.files)
			src := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), tc.files, New(), nil)
			defer src.Close()
			facts, err := src.Load(t.Context(), []string{"calls", "imports"})
			testutil.FailErr(t, "load", err)
			if len(facts.Tables["diagnostics"]) != 0 {
				t.Fatalf("unexpected diagnostics before rename: %v", facts.Tables["diagnostics"])
			}
			var target string
			for _, d := range facts.Tables["definitions"] {
				if d[1] == "f" && d[4] == tc.provider {
					target = d[0].(string)
					break
				}
			}
			if target == "" {
				t.Fatalf("missing definition f in %s", tc.provider)
			}
			plan, err := src.Preview(t.Context(), relation.Intent{
				RootID: "fixture", SnapshotID: "view", OperationID: "rename", PlanID: "plan",
				Rename: &relation.Rename{DefinitionID: target, NewName: "fresh"},
			})
			testutil.FailErr(t, "preview", err)
			if plan.Reason != "" || len(plan.Hunks) == 0 {
				t.Fatalf("rename refused: %+v", plan)
			}
			edited := applyRenameHunks(t, tc.files, plan.Hunks)
			if edited[tc.decoy] != tc.files[tc.decoy] {
				t.Fatalf("decoy modified: got %q want %q", edited[tc.decoy], tc.files[tc.decoy])
			}
			if !strings.Contains(edited[tc.provider], "pub fn fresh()") {
				t.Fatalf("provider visibility or name altered: %q", edited[tc.provider])
			}
			if !strings.Contains(edited[tc.caller], tc.wantImport) || !strings.Contains(edited[tc.caller], tc.wantCallText) {
				t.Fatalf("caller rewrite mismatch: %q", edited[tc.caller])
			}
			requireWellFormed(t, edited)
			after := edited.inspect(t, graph.NewCacheWithBudget(nil), New())
			for _, row := range after.Tables["diagnostics"] {
				if row[0] == "parse_recovery" {
					t.Fatalf("unexpected parse_recovery diagnostic after rename: %v", row)
				}
			}
			freshIDs, gIDs, keepIDs, decoyFIDs, decoyHIDs := map[any]bool{}, map[any]bool{}, map[any]bool{}, map[any]bool{}, map[any]bool{}
			for _, d := range after.Tables["definitions"] {
				switch {
				case d[1] == "f" && d[4] == tc.provider:
					t.Fatalf("old definition f still present in %s", tc.provider)
				case d[1] == "fresh" && d[4] == tc.provider:
					freshIDs[d[0]] = true
				case d[1] == "g" && d[4] == tc.caller:
					gIDs[d[0]] = true
				case d[1] == "keep" && d[4] == tc.caller:
					keepIDs[d[0]] = true
				case d[1] == "other" && d[4] == tc.decoy:
					decoyFIDs[d[0]] = true
				case d[1] == "h" && d[4] == tc.decoy:
					decoyHIDs[d[0]] = true
				}
			}
			if len(freshIDs) != 1 || len(gIDs) != 1 || len(keepIDs) != 1 || len(decoyFIDs) != 1 || len(decoyHIDs) != 1 {
				t.Fatalf("post-rename definitions mismatch: fresh=%v g=%v keep=%v decoyF=%v decoyH=%v", freshIDs, gIDs, keepIDs, decoyFIDs, decoyHIDs)
			}
			wantAlias := "fresh"
			if tc.alias != "" {
				wantAlias = tc.alias
			}
			importOK := false
			for _, imp := range after.Tables["imports"] {
				if imp[1] == tc.caller && imp[4] == wantAlias && imp[5] == tc.provider && imp[6] == "resolved" {
					importOK = true
				}
			}
			if !importOK {
				t.Fatalf("post-rename import missing (alias=%q): %v", wantAlias, after.Tables["imports"])
			}
			var gTargets, hTargets []any
			for _, c := range after.Tables["calls"] {
				if gIDs[c[6]] {
					gTargets = append(gTargets, c[7])
				}
				if decoyHIDs[c[6]] {
					hTargets = append(hTargets, c[7])
				}
			}
			if len(gTargets) != 1 || !freshIDs[gTargets[0]] {
				t.Fatalf("caller g resolved to %v, want %v", gTargets, freshIDs)
			}
			if len(hTargets) != 1 || !decoyFIDs[hTargets[0]] {
				t.Fatalf("decoy h resolved to %v, want %v", hTargets, decoyFIDs)
			}
		})
	}
}

func TestCairoVisibilityAndShadowingRestrictions(t *testing.T) {
	restricted := []struct {
		name string
		decl string
	}{
		{"private", "fn f() -> felt252 { 1 }\n"},
		{"pub-crate", "pub(crate) fn f() -> felt252 { 1 }\n"},
		{"pub-super", "pub(super) fn f() -> felt252 { 1 }\n"},
		{"pub-in-path", "pub(in super::m) fn f() -> felt252 { 1 }\n"},
	}
	for _, tc := range restricted {
		t.Run(tc.name, func(t *testing.T) {
			w := workspace{
				"b.cairo": tc.decl,
				"m.cairo": "use super::b::f;\nfn g() -> felt252 { f() }\n",
			}
			requireWellFormed(t, w)
			facts := w.inspect(t, graph.NewCacheWithBudget(nil), New())
			if len(facts.Tables["calls"]) != 0 {
				t.Fatalf("%s export crossed module boundary: %v", tc.name, facts.Tables["calls"])
			}
			if len(facts.Tables["unresolved_calls"]) == 0 {
				t.Fatalf("%s call should remain unresolved", tc.name)
			}
		})
	}

	t.Run("parameter-shadowing", func(t *testing.T) {
		w := workspace{
			"b.cairo": "pub fn f() -> felt252 { 1 }\n",
			"m.cairo": "use super::b::f;\nfn g(f: felt252) -> felt252 { f() }\n",
		}
		requireWellFormed(t, w)
		facts := w.inspect(t, graph.NewCacheWithBudget(nil), New())
		if len(facts.Tables["calls"]) != 0 {
			t.Fatalf("shadowed parameter resolved to imported export: %v", facts.Tables["calls"])
		}
	})
}

func TestCairoUncertainOrMalformedExportRefused(t *testing.T) {
	cases := []struct {
		name         string
		files        workspace
		wantDiag     string
		wantReason   string
		providerFile string
	}{
		{
			name:         "malformed-visibility",
			providerFile: "b.cairo",
			files: workspace{
				"b.cairo": "pub(broken) fn f() -> felt252 { 1 }\n",
				"m.cairo": "use super::b::f;\nfn g() -> felt252 { f() }\n",
			},
			wantDiag:   "parse_recovery",
			wantReason: "incomplete_source",
		},
		{
			name:         "malformed-function-signature",
			providerFile: "b.cairo",
			files: workspace{
				"b.cairo": "pub fn f( -> felt252 { 1 }\n",
				"m.cairo": "use super::b::f;\nfn g() -> felt252 { f() }\n",
			},
			wantDiag:   "parse_recovery",
			wantReason: "incomplete_source",
		},
		{
			name:         "ambiguous-duplicate-export",
			providerFile: "b.cairo",
			files: workspace{
				"b.cairo": "pub fn f() -> felt252 { 1 }\npub fn f() -> felt252 { 2 }\n",
				"m.cairo": "use super::b::f;\nfn g() -> felt252 { f() }\n",
			},
		},
		{
			name:         "unrelated-same-name-symbol-refused",
			providerFile: "b.cairo",
			files: workspace{
				"b.cairo":     "pub fn f() -> felt252 { 1 }\n",
				"m.cairo":     "use super::b::f;\nfn g() -> felt252 { f() }\n",
				"decoy.cairo": "fn f() -> felt252 { 9 }\nfn h() -> felt252 { f() }\n",
			},
			wantReason: "unsafe_rename",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), tc.files, New(), nil)
			defer src.Close()
			facts, err := src.Load(t.Context(), []string{"calls", "imports"})
			testutil.FailErr(t, "load", err)
			if tc.wantDiag != "" {
				found := false
				for _, row := range facts.Tables["diagnostics"] {
					if row[0] == tc.wantDiag && row[4] == tc.providerFile {
						found = true
					}
				}
				if !found {
					t.Fatalf("missing %s diagnostic on %s: %v", tc.wantDiag, tc.providerFile, facts.Tables["diagnostics"])
				}
			}
			var target string
			for _, d := range facts.Tables["definitions"] {
				if d[1] == "f" && d[4] == tc.providerFile {
					target = d[0].(string)
					break
				}
			}
			if target == "" {
				// A malformed signature may yield no definition at all; that also prevents any edit.
				if tc.wantDiag != "" {
					return
				}
				t.Fatalf("missing definition f in %s: %v", tc.providerFile, facts.Tables["definitions"])
			}
			plan, err := src.Preview(t.Context(), relation.Intent{
				RootID: "fixture", SnapshotID: "view", OperationID: "rename", PlanID: "plan",
				Rename: &relation.Rename{DefinitionID: target, NewName: "fresh"},
			})
			testutil.FailErr(t, "preview", err)
			if plan.Reason == "" || len(plan.Hunks) != 0 {
				t.Fatalf("uncertain or malformed export was admitted: %+v", plan)
			}
			if tc.wantReason != "" && plan.Reason != tc.wantReason {
				t.Fatalf("refusal reason = %q, want %q", plan.Reason, tc.wantReason)
			}
		})
	}
}
