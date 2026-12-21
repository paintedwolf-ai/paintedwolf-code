package sourceparse

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

func leftOutSetsFromSnapshot(t *testing.T, snap relation.Snapshot) map[string]int {
	t.Helper()
	cols := schemaCols(t, "diagnostics")
	out := map[string]int{}
	for _, row := range snap.Tables["diagnostics"] {
		if reqString(t, row, cols, "reason") != "origin_left_out" {
			continue
		}
		if optString(t, row, cols, "path") != "" {
			continue
		}
		detailStr := optString(t, row, cols, "detail")
		var d struct {
			Lang   string   `json:"lang"`
			Set    string   `json:"set"`
			Causes []string `json:"causes"`
			Paths  []string `json:"paths"`
			Count  int      `json:"count"`
		}
		if err := json.Unmarshal([]byte(detailStr), &d); err != nil {
			t.Fatalf("invalid origin_left_out detail %q: %v", detailStr, err)
		}
		if d.Count <= 0 || len(d.Causes) == 0 {
			t.Fatalf("empty origin_left_out detail: %+v", d)
		}
		out[d.Lang+":"+d.Set]++
	}
	return out
}

func omissionReasonsByPath(t *testing.T, snap relation.Snapshot) map[string]string {
	t.Helper()
	cols := schemaCols(t, "diagnostics")
	out := map[string]string{}
	for _, row := range snap.Tables["diagnostics"] {
		if reqString(t, row, cols, "stage") != "parse" {
			continue
		}
		if p := optString(t, row, cols, "path"); p != "" {
			out[p] = reqString(t, row, cols, "reason")
		}
	}
	return out
}

func resolutionReasonsByPath(t *testing.T, snap relation.Snapshot) map[string]map[string]int {
	t.Helper()
	cols := schemaCols(t, "diagnostics")
	out := map[string]map[string]int{}
	for _, row := range snap.Tables["diagnostics"] {
		if optString(t, row, cols, "relation") != "calls" || reqString(t, row, cols, "stage") != "resolution" {
			continue
		}
		p := optString(t, row, cols, "path")
		if p == "" || strings.HasPrefix(p, "pad_") {
			continue
		}
		reason := reqString(t, row, cols, "reason")
		if reason == "unknown_result_use" || reason == "partial_provider" {
			continue
		}
		if out[p] == nil {
			out[p] = map[string]int{}
		}
		out[p][reason]++
	}
	return out
}

func loadSummaryOrDocSnapshot(t *testing.T, v graph.View, budget relation.Budget, wantSummary bool) relation.Snapshot {
	t.Helper()
	cache := graph.NewCacheWithBudget(nil)
	t.Cleanup(func() { testutil.FailErr(t, "close cache", cache.Close()) })
	src := graph.NewSourceWithBudget(cache, v, New(), budget)
	t.Cleanup(func() { testutil.FailErr(t, "close source", src.Close()) })
	snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
	testutil.FailErr(t, "load snapshot", err)
	misses := cache.Stats().ModuleMisses
	if wantSummary && misses == 0 {
		t.Fatalf("expected summary projection, got ModuleMisses=0")
	}
	if !wantSummary && misses != 0 {
		t.Fatalf("expected full-document analysis, got ModuleMisses=%d", misses)
	}
	return snap
}

// A2, A3, A15 on the production 32+ file summary projection and full-document
// store: leaving out any file by size or by budget never adds a row (A2), names
// the structured omission and origin_left_out cause matching full analysis
// while competing claims preserve their designated ambiguous reason (A15), and
// partial inventory resolves no cross-file edges (A3).
func TestAllLanguageSummaryOmissionsAndPartialInventory(t *testing.T) {
	for _, fx := range originRouteFixtures {
		t.Run("omission/"+fx.route, func(t *testing.T) {
			fullDocSnap := loadSummaryOrDocSnapshot(t, fx.files, nil, false)
			fullBase := padWorkspaceTo(fx.files, len(fx.files)+32)
			fullSumSnap := loadSummaryOrDocSnapshot(t, fullBase, nil, true)
			fullCalls := callRowMultiset(t, fullSumSnap)
			if !maps.Equal(callRowMultiset(t, fullDocSnap), fullCalls) {
				t.Fatalf("baseline doc vs summary mismatch")
			}

			for _, target := range slices.Sorted(maps.Keys(fx.files)) {
				// 1a. Size omission (oversized) on both doc and summary stores.
				leftOutDoc := oversizedCopy(fx.files, target)
				leftOutSum := padWorkspaceTo(leftOutDoc, len(leftOutDoc)+32)

				docSnap := loadSummaryOrDocSnapshot(t, leftOutDoc, nil, false)
				sumSnap := loadSummaryOrDocSnapshot(t, leftOutSum, nil, true)
				if docOm := omissionReasonsByPath(t, docSnap); docOm[target] != "oversized" {
					t.Fatalf("doc store missing oversized omission for %s: %v", target, docOm)
				}
				if sumOm := omissionReasonsByPath(t, sumSnap); sumOm[target] != "oversized" {
					t.Fatalf("summary store missing oversized omission for %s: %v", target, sumOm)
				}
				sumCalls := callRowMultiset(t, sumSnap)
				for row, count := range sumCalls {
					if fullCalls[row] < count {
						t.Fatalf("A2 violated on summaries (oversized %s): added call row %+v", target, row)
					}
				}
				if !maps.Equal(callRowMultiset(t, docSnap), sumCalls) {
					t.Fatalf("oversized %s calls mismatch doc vs summary\ndoc: %v\nsum: %v", target, callRowMultiset(t, docSnap), sumCalls)
				}
				docSets := leftOutSetsFromSnapshot(t, docSnap)
				sumSets := leftOutSetsFromSnapshot(t, sumSnap)
				if !maps.Equal(docSets, sumSets) {
					t.Fatalf("A15 oversized %s origin_left_out sets mismatch\ndoc: %v\nsum: %v", target, docSets, sumSets)
				}
				if target == fx.declaringFile && len(sumSets) == 0 {
					t.Fatalf("A15 oversized declaring file %s emitted no origin_left_out sets", target)
				}

				// 1b. Targeted budget omission (resource_limit) on both stores.
				paddedDoc, denyBytes := padUniqueSize(fx.files, target)
				paddedSum := padWorkspaceTo(paddedDoc, len(paddedDoc)+32)
				fullPadded := callRowMultiset(t, loadSummaryOrDocSnapshot(t, paddedDoc, nil, false))

				tbDoc := &targetedBudget{targetBytes: denyBytes}
				docBudgetSnap := loadSummaryOrDocSnapshot(t, targetedBudgetView{workspace: paddedDoc, target: target, budget: tbDoc}, tbDoc, false)
				if !tbDoc.deniedTarget || omissionReasonsByPath(t, docBudgetSnap)[target] != "resource_limit" {
					t.Fatalf("doc store targeted budget did not omit %s with resource_limit: denied=%t om=%v",
						target, tbDoc.deniedTarget, omissionReasonsByPath(t, docBudgetSnap))
				}

				tbSum := &targetedBudget{targetBytes: denyBytes}
				sumBudgetSnap := loadSummaryOrDocSnapshot(t, targetedBudgetView{workspace: paddedSum, target: target, budget: tbSum}, tbSum, true)
				if !tbSum.deniedTarget || omissionReasonsByPath(t, sumBudgetSnap)[target] != "resource_limit" {
					t.Fatalf("summary store targeted budget did not omit %s with resource_limit: denied=%t om=%v",
						target, tbSum.deniedTarget, omissionReasonsByPath(t, sumBudgetSnap))
				}
				sumBudgetCalls := callRowMultiset(t, sumBudgetSnap)
				for row, count := range sumBudgetCalls {
					if fullPadded[row] < count {
						t.Fatalf("A2 violated on summaries (resource_limit %s): added call row %+v", target, row)
					}
				}
				if !maps.Equal(callRowMultiset(t, docBudgetSnap), sumBudgetCalls) {
					t.Fatalf("resource_limit %s calls mismatch doc vs summary\ndoc: %v\nsum: %v",
						target, callRowMultiset(t, docBudgetSnap), sumBudgetCalls)
				}
				docBudgetSets := leftOutSetsFromSnapshot(t, docBudgetSnap)
				sumBudgetSets := leftOutSetsFromSnapshot(t, sumBudgetSnap)
				if !maps.Equal(docBudgetSets, sumBudgetSets) {
					t.Fatalf("A15 resource_limit %s origin_left_out sets mismatch\ndoc: %v\nsum: %v",
						target, docBudgetSets, sumBudgetSets)
				}
				if target == fx.declaringFile && len(sumBudgetSets) == 0 {
					t.Fatalf("A15 resource_limit declaring file %s emitted no origin_left_out sets", target)
				}
			}

			// 2. Competing claims preserve the designated ambiguous reason on
			//    both stores (never collapsing to unbounded_dispatch or origin_left_out).
			if len(fx.competing) > 0 {
				comp := maps.Clone(fx.files)
				maps.Copy(comp, fx.competing)
				compDocSnap := loadSummaryOrDocSnapshot(t, comp, nil, false)
				compSumSnap := loadSummaryOrDocSnapshot(t, padWorkspaceTo(comp, len(comp)+32), nil, true)
				if got := leftOutSetsFromSnapshot(t, compSumSnap); len(got) != 0 {
					t.Fatalf("A15 competing control emitted unexpected origin_left_out: %v", got)
				}
				if cf := crossFileCalls(t, compSumSnap); len(cf) != 0 {
					t.Fatalf("A15 competing control invented cross-file call: %v", cf)
				}
				docReasons := resolutionReasonsByPath(t, compDocSnap)
				sumReasons := resolutionReasonsByPath(t, compSumSnap)
				if len(docReasons) != len(sumReasons) {
					t.Fatalf("A15 competing reasons path mismatch\ndoc: %v\nsum: %v", docReasons, sumReasons)
				}
				sawAmbiguous := false
				for p, want := range docReasons {
					got := sumReasons[p]
					if !maps.Equal(want, got) {
						t.Fatalf("A15 competing reasons mismatch for %s\ndoc: %v\nsum: %v", p, want, got)
					}
					for reason := range got {
						if reason == "ambiguous_module" || reason == "ambiguous_import" || reason == "ambiguous_target" || reason == "unproven_submodule" {
							sawAmbiguous = true
						}
					}
				}
				if !sawAmbiguous {
					t.Fatalf("A15 competing control lost designated ambiguous reason: %v", sumReasons)
				}
			}
		})
		t.Run("partial_inventory/"+fx.route, func(t *testing.T) {
			padded := padWorkspaceTo(fx.files, len(fx.files)+32)
			padded["zzz_overflow.py"] = "# past cap\n"
			v := cappedInventoryView{workspace: padded, cap: len(padded) - 1}
			snap := loadSummaryOrDocSnapshot(t, v, nil, true)
			if cf := crossFileCalls(t, snap); len(cf) != 0 {
				t.Fatalf("A3 violated on summaries: partial inventory resolved cross-file calls %v", cf)
			}
		})
	}
}

// F26: Full-document resolution (resolve.go) and summary projection (callee.go)
// share classifyUnresolved as a single owner across ambiguity, single
// noncallable, candidate overflow, and missing origin without manufacturing
// candidate rows on summary reads.
func TestSharedUnresolvedClassificationParity(t *testing.T) {
	var overflowDecls strings.Builder
	overflowDecls.WriteString("package pkg\n")
	for range graph.MaxCandidates + 2 {
		overflowDecls.WriteString("func F() int { return 1 }\n")
	}
	overflow := workspace{
		"pkg/decls.go":  overflowDecls.String(),
		"pkg/caller.go": "package pkg\nfunc Caller() int { return F() }\n",
	}
	cases := []struct {
		name       string
		files      workspace
		callerPath string
		wantReason string
	}{
		{
			name: "ambiguous_target",
			files: workspace{
				"pkg/a.go":      "package pkg\nfunc F() int { return 1 }\n",
				"pkg/b.go":      "package pkg\nfunc F() int { return 2 }\n",
				"pkg/caller.go": "package pkg\nfunc Caller() int { return F() }\n",
			},
			callerPath: "pkg/caller.go",
			wantReason: "ambiguous_target",
		},
		{
			name: "unknown_callable",
			files: workspace{
				"box.py":    "class Box:\n    pass\n",
				"caller.py": "from box import Box\ndef g():\n    return Box()\n",
			},
			callerPath: "caller.py",
			wantReason: "unknown_callable",
		},
		{
			name:       "candidate_overflow",
			files:      overflow,
			callerPath: "pkg/caller.go",
			wantReason: "candidate_overflow",
		},
		{
			name: "origin_left_out",
			files: oversizedCopy(workspace{
				"lib.py":    "def f():\n    return 1\n",
				"caller.py": "from lib import f\ndef g():\n    return f()\n",
			}, "lib.py"),
			callerPath: "caller.py",
			wantReason: "origin_left_out",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			docSnap := loadSummaryOrDocSnapshot(t, tc.files, nil, false)
			sumSnap := loadSummaryOrDocSnapshot(t, padWorkspaceTo(tc.files, len(tc.files)+32), nil, true)
			if len(sumSnap.Tables["call_candidates"]) != 0 {
				t.Fatalf("summary read manufactured %d call_candidates rows", len(sumSnap.Tables["call_candidates"]))
			}
			docReasons := resolutionReasonsByPath(t, docSnap)
			sumReasons := resolutionReasonsByPath(t, sumSnap)
			if !maps.Equal(docReasons[tc.callerPath], sumReasons[tc.callerPath]) {
				t.Fatalf("%s reason mismatch on %s\ndoc: %v\nsum: %v", tc.name, tc.callerPath, docReasons[tc.callerPath], sumReasons[tc.callerPath])
			}
			if sumReasons[tc.callerPath][tc.wantReason] == 0 {
				t.Fatalf("%s missing expected reason %q on %s: got %v", tc.name, tc.wantReason, tc.callerPath, sumReasons[tc.callerPath])
			}
		})
	}
}
