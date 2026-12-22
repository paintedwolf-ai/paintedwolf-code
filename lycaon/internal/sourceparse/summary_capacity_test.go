package sourceparse

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

type capacityRun struct {
	snap     relation.Snapshot
	stats    graph.Stats
	peak     int64
	held     int64
	retained int64
}

type capacityLoader func(limit int64) capacityRun

func newColdCapacityLoader(t *testing.T, v graph.View) capacityLoader {
	return func(limit int64) capacityRun {
		t.Helper()
		budget := &capped{limit: limit}
		retained := &capped{limit: 1 << 40}
		cache := graph.NewCacheWithBudget(retained)
		src := graph.NewSourceWithBudget(cache, v, New(), budget)
		snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
		testutil.FailErr(t, "load snapshot with budget", err)
		stats := cache.Stats()
		testutil.FailErr(t, "close source", src.Close())
		testutil.FailErr(t, "close cache", cache.Close())
		return capacityRun{
			snap:     snap,
			stats:    stats,
			peak:     budget.peak,
			held:     budget.held,
			retained: retained.held,
		}
	}
}

func newPartiallyWarmCapacityLoader(t *testing.T, w workspace) capacityLoader {
	half := workspace{}
	keys := slices.Sorted(maps.Keys(w))
	for _, k := range keys[:len(keys)/2] {
		half[k] = w[k]
	}
	warmSeed := padWorkspaceTo(half, 32)
	return func(limit int64) capacityRun {
		t.Helper()
		retained := &capped{limit: 1 << 40}
		cache := graph.NewCacheWithBudget(retained)
		s0 := graph.NewSourceWithBudget(cache, snapshotView{workspace: warmSeed, rootID: "pw-root", snapID: "1"}, New(), nil)
		_, err := s0.Load(t.Context(), []string{"calls"})
		testutil.FailErr(t, "seed partial cache", err)
		testutil.FailErr(t, "close seed source", s0.Close())
		before := cache.Stats()

		budget := &capped{limit: limit}
		s1 := graph.NewSourceWithBudget(cache, snapshotView{workspace: w, rootID: "pw-root", snapID: "1"}, New(), budget)
		snap, err := s1.Load(t.Context(), []string{"calls", "definitions"})
		testutil.FailErr(t, "load partial warm", err)
		after := cache.Stats()
		testutil.FailErr(t, "close partial source", s1.Close())
		testutil.FailErr(t, "close partial cache", cache.Close())
		return capacityRun{
			snap: snap,
			stats: graph.Stats{
				ModuleHits:   after.ModuleHits - before.ModuleHits,
				ModuleMisses: after.ModuleMisses - before.ModuleMisses,
			},
			peak:     budget.peak,
			held:     budget.held,
			retained: retained.held,
		}
	}
}

// Shared constrained-capacity law across cold and partially warm runs:
// measure unbounded demand, verify cache-state counters, step below peak,
// enforce peak <= limit with zero leaks, zero invented call rows, and
// structured resource_limit omissions.
func assertConstrainedSnapshotCapacity(t *testing.T, label string, load capacityLoader, wantMixedHits bool) {
	t.Helper()
	full := load(1 << 40)
	if full.held != 0 || full.retained != 0 {
		t.Fatalf("%s unbounded run leaked budget: held=%d retained=%d", label, full.held, full.retained)
	}
	if om := omissionReasonsByPath(t, full.snap); len(om) != 0 {
		t.Fatalf("%s unbounded run omitted files: %v", label, om)
	}
	if wantMixedHits && (full.stats.ModuleHits == 0 || full.stats.ModuleMisses == 0) {
		t.Fatalf("%s expected mixed cache hits and misses, got %+v", label, full.stats)
	}
	fullCalls := callRowMultiset(t, full.snap)
	sawOmission := false
	for _, limit := range []int64{full.peak - 1, full.peak * 3 / 4, full.peak / 2, full.peak / 4, full.peak / 8} {
		if limit <= 0 {
			continue
		}
		under := load(limit)
		if under.peak > limit || under.held != 0 || under.retained != 0 {
			t.Fatalf("%s limit %d exceeded or leaked: peak=%d held=%d retained=%d", label, limit, under.peak, under.held, under.retained)
		}
		for row, count := range callRowMultiset(t, under.snap) {
			if fullCalls[row] < count {
				t.Fatalf("%s limit %d invented call row %+v", label, limit, row)
			}
		}
		if om := omissionReasonsByPath(t, under.snap); len(om) > 0 {
			sawOmission = true
			break
		}
	}
	if !sawOmission {
		t.Fatalf("%s produced no structured resource_limit omissions below peak %d", label, full.peak)
	}
}

func checkWholeFileSubset(t *testing.T, rows, fullRows []string) map[string]int {
	t.Helper()
	fullByPath := map[string][]string{}
	for _, r := range fullRows {
		parts := strings.Split(r, "|")
		if len(parts) < 3 {
			continue
		}
		fullByPath[parts[2]] = append(fullByPath[parts[2]], r)
	}
	gotByPath := map[string][]string{}
	for _, r := range rows {
		parts := strings.Split(r, "|")
		if len(parts) < 3 {
			continue
		}
		gotByPath[parts[2]] = append(gotByPath[parts[2]], r)
	}
	counts := map[string]int{}
	for p, got := range gotByPath {
		want, ok := fullByPath[p]
		if !ok {
			t.Fatalf("invented rows for unknown path %s: %v", p, got)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("partial file %s kept: got %d rows, want %d", p, len(got), len(want))
		}
		counts[p] = len(got)
	}
	return counts
}

// Distinct warm-session contract: warm steady-state matches cold rows, and
// stepped limits preserve whole-file subset, monotonicity, and incompleteness.
func assertWarmSessionCapacity(t *testing.T, w workspace, routeCalls string) {
	t.Helper()
	coldBase := openSession(t, w)
	coldFull := coldBase.run(1<<40, routeCalls)
	coldBase.close()
	if coldFull.kind != "" || len(coldFull.rows) == 0 {
		t.Fatalf("cold baseline failed: %+v", coldFull)
	}

	warmSess := openSession(t, w)
	defer warmSess.close()
	_ = warmSess.run(1<<40, routeCalls)
	warmFull := warmSess.run(1<<40, routeCalls)
	if warmFull.kind != "" || !slices.Equal(warmFull.rows, coldFull.rows) {
		t.Fatalf("warm baseline diverged from cold: %+v", warmFull)
	}
	prevPaths := len(w)
	for _, limit := range []int64{warmFull.peak, warmFull.peak - 1, warmFull.peak - 4096, warmFull.peak - 16384} {
		got := warmSess.run(limit, routeCalls)
		if got.kind != "" {
			t.Fatalf("warm limit %d ended %s", limit, got.kind)
		}
		kept := checkWholeFileSubset(t, got.rows, warmFull.rows)
		if len(kept) > prevPaths {
			t.Fatalf("warm monotonicity violated at limit %d: kept %d > prev %d", limit, len(kept), prevPaths)
		}
		if limit < warmFull.peak && (got.status != 3 || !got.incomplete) {
			t.Fatalf("warm limit %d below peak claimed completeness: status=%d incomplete=%t", limit, got.status, got.incomplete)
		}
		prevPaths = len(kept)
	}
}

// A5 & A6: Measured need per language on 33-file summary inventories.
func TestAllLanguageSummaryMeasuredNeed(t *testing.T) {
	const files = 33
	const callTally = "SELECT count(*), count(DISTINCT path) FROM calls;"
	const defTally = "SELECT count(*), count(DISTINCT path) FROM definitions;"
	var measured int
	for _, s := range grammar.Samples {
		t.Run(s.Lang, func(t *testing.T) {
			w := project(s.Lang, s.Path, s.Text, files, 1)
			probe := openSession(t, w)
			defer probe.close()
			tally := callTally
			warm := probe.run(1<<40, callTally)
			var totalRows, totalPaths int
			if len(warm.rows) == 1 {
				fmt.Sscanf(warm.rows[0], "%d|%d", &totalRows, &totalPaths)
			}
			if totalRows == 0 {
				tally = defTally
				warm = probe.run(1<<40, defTally)
				if len(warm.rows) == 1 {
					fmt.Sscanf(warm.rows[0], "%d|%d", &totalRows, &totalPaths)
				}
			}
			full := probe.run(1<<40, tally)
			if full.kind != "" || full.limitedFiles != 0 || totalRows == 0 || totalPaths != files {
				t.Fatalf("unexpected unbounded tally %+v (rows=%d paths=%d)", full, totalRows, totalPaths)
			}
			t.Logf("%-14s tally=%-11s peak=%d rows=%d", s.Lang, strings.Fields(tally)[3], full.peak, totalRows)

			for _, delta := range []int64{0, 1} {
				got := probe.run(full.peak+delta, tally)
				if got.kind != "" || got.limitedFiles != 0 || got.status != full.status || got.incomplete != full.incomplete || !slices.Equal(got.rows, full.rows) {
					t.Fatalf("peak+%d (%d) changed result: got=%+v want=%+v", delta, full.peak+delta, got, full)
				}
			}
			under := probe.run(full.peak-1, tally)
			if under.kind != "" || len(under.rows) != 1 {
				t.Fatalf("peak-1 (%d) failed load instead of leaving files out: %+v", full.peak-1, under)
			}
			var uRows, uPaths int
			fmt.Sscanf(under.rows[0], "%d|%d", &uRows, &uPaths)
			per := totalRows / files
			if under.status != 3 || !under.incomplete || uPaths >= files || under.limitedFiles != int64(files-uPaths) {
				t.Fatalf("peak-1 (%d) did not leave files out: status=%d incomplete=%t paths=%d/%d limitedFiles=%d", full.peak-1, under.status, under.incomplete, uPaths, files, under.limitedFiles)
			}
			if uRows != uPaths*per {
				t.Fatalf("peak-1 kept partial file: %d rows across %d paths (%d per file)", uRows, uPaths, per)
			}
			measured++
		})
	}
	if measured != len(grammar.Samples) {
		t.Fatalf("measured %d of %d grammars", measured, len(grammar.Samples))
	}
}

// A5 & A6: Cold, warm, and partially warm constrained-capacity checks on
// projects with local calls and shared declaring-file cross-file routes.
func TestSummaryColdWarmPartiallyWarmConstrainedCapacity(t *testing.T) {
	const routeCalls = "SELECT caller_id,callee_id,path,line,col FROM calls ORDER BY 3,4,5,1,2;"
	cases := []struct {
		name      string
		files     workspace
		localTmpl func(i int) (string, string)
	}{
		{
			name: "javascript_shared_decl_and_local",
			files: workspace{
				"shared.js": "export function shared() { return 1 }\n",
				"entry.js":  "import { shared } from './shared.js';\nexport function entry() { return shared() }\n",
			},
			localTmpl: func(i int) (string, string) {
				return fmt.Sprintf("local_%02d.js", i), fmt.Sprintf("function helper_%d(){return %d}\nexport function run_%d(){return helper_%d()}\n", i, i, i, i)
			},
		},
		{
			name: "go_shared_pkg_and_local",
			files: workspace{
				"pkg/shared.go": "package pkg\nfunc Shared() int { return 1 }\n",
				"pkg/entry.go":  "package pkg\nfunc Entry() int { return Shared() }\n",
			},
			localTmpl: func(i int) (string, string) {
				return fmt.Sprintf("m%02d/local.go", i), fmt.Sprintf("package m%02d\nfunc helper() int { return %d }\nfunc Run() int { return helper() }\n", i, i)
			},
		},
		{
			name: "python_shared_decl_and_local",
			files: workspace{
				"shared.py": "def shared():\n    return 1\n",
				"entry.py":  "from shared import shared\ndef entry():\n    return shared()\n",
			},
			localTmpl: func(i int) (string, string) {
				return fmt.Sprintf("local_%02d.py", i), fmt.Sprintf("def helper():\n    return %d\ndef run():\n    return helper()\n", i)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := maps.Clone(tc.files)
			for i := 0; len(w) < 34; i++ {
				p, src := tc.localTmpl(i)
				w[p] = src
			}
			assertWarmSessionCapacity(t, w, routeCalls)
			assertConstrainedSnapshotCapacity(t, "cold", newColdCapacityLoader(t, w), false)
			assertConstrainedSnapshotCapacity(t, "partially_warm", newPartiallyWarmCapacityLoader(t, w), true)
		})
	}
}

// Many unresolved call sites with few definitions must be bounded under the
// invocation account and roll back atomically on ErrLimit without leaking
// partial definitions or diagnostics for omitted files.
func TestSummaryUnresolvedDiagnosticsBudgetAndAtomicRollback(t *testing.T) {
	const (
		files       = 33
		unresPerDoc = 400
	)
	var body strings.Builder
	body.WriteString("def f():\n")
	for i := range unresPerDoc {
		fmt.Fprintf(&body, "    missing_%d()\n", i)
	}
	src := body.String()
	w := workspace{}
	for i := range files {
		w[fmt.Sprintf("u_%02d.py", i)] = src
	}

	load := newColdCapacityLoader(t, w)
	full := load(1 << 40)
	if full.held != 0 || full.retained != 0 {
		t.Fatalf("unbounded unresolved run leaked budget: held=%d retained=%d", full.held, full.retained)
	}
	if got := len(full.snap.Tables["definitions"]); got != files*2 {
		t.Fatalf("unbounded definitions=%d, want %d", got, files*2)
	}
	fullResByPath := resolutionReasonsByPath(t, full.snap)
	if len(fullResByPath) != files {
		t.Fatalf("unbounded unresolved paths=%d, want %d", len(fullResByPath), files)
	}
	for p, reasons := range fullResByPath {
		total := 0
		for _, c := range reasons {
			total += c
		}
		if total != unresPerDoc {
			t.Fatalf("file %s unresolved count=%d, want %d", p, total, unresPerDoc)
		}
	}

	limit := full.peak - int64(unresPerDoc*256*4)
	if limit <= 0 {
		limit = full.peak / 2
	}
	tight := load(limit)
	if tight.peak > limit || tight.held != 0 || tight.retained != 0 {
		t.Fatalf("tight unresolved run exceeded or leaked: peak=%d limit=%d held=%d retained=%d", tight.peak, limit, tight.held, tight.retained)
	}
	omitted := omissionReasonsByPath(t, tight.snap)
	if len(omitted) == 0 || len(omitted) == files {
		t.Fatalf("expected partial file omission under tight diagnostic budget %d (fullPeak=%d), got %d/%d omitted", limit, full.peak, len(omitted), files)
	}
	for p, reason := range omitted {
		if reason != "resource_limit" {
			t.Fatalf("unexpected omission reason for %s: %q", p, reason)
		}
	}
	defCols := schemaCols(t, "definitions")
	defPaths := map[string]int{}
	for _, row := range tight.snap.Tables["definitions"] {
		defPaths[reqString(t, row, defCols, "path")]++
	}
	omittedCalls := map[string]string{}
	omittedDefs := map[string]string{}
	diagCols := schemaCols(t, "diagnostics")
	for _, row := range tight.snap.Tables["diagnostics"] {
		if reqString(t, row, diagCols, "stage") != "parse" {
			continue
		}
		path := reqString(t, row, diagCols, "path")
		reason := reqString(t, row, diagCols, "reason")
		switch reqString(t, row, diagCols, "relation") {
		case "calls":
			omittedCalls[path] = reason
		case "definitions":
			omittedDefs[path] = reason
		}
	}
	tightResByPath := resolutionReasonsByPath(t, tight.snap)
	for p := range w {
		if omittedDefs[p] != "" {
			if defPaths[p] != 0 {
				t.Fatalf("omitted file %s leaked partial definitions after rollback: defs=%d", p, defPaths[p])
			}
		} else if defPaths[p] != 2 {
			t.Fatalf("kept file %s defs=%d, want 2", p, defPaths[p])
		}
		if omittedCalls[p] != "" {
			if len(tightResByPath[p]) != 0 {
				t.Fatalf("omitted file %s leaked partial diagnostics after rollback: diags=%v", p, tightResByPath[p])
			}
			continue
		}
		total := 0
		for _, c := range tightResByPath[p] {
			total += c
		}
		if total != unresPerDoc {
			t.Fatalf("kept file %s unresolved diagnostics=%d, want %d", p, total, unresPerDoc)
		}
	}
}
