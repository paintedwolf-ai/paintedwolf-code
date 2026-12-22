package sourceparse

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
)

type peakBudget struct {
	mu   sync.Mutex
	held int64
	peak int64
}

func (b *peakBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	b.mu.Lock()
	b.held += n
	if b.held > b.peak {
		b.peak = b.held
	}
	b.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			b.held -= n
			b.mu.Unlock()
		})
	}, nil
}

func (b *peakBudget) snapshot() (held, peak int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held, b.peak
}

func buildCalleeScaleWorkspace(unrelatedCalls int) workspace {
	const paddingFiles = 32
	w := workspace{
		"lib.py": "def target():\n    return 1\n\ndef noise():\n    return 2\n",
		"app.py": "from lib import target\n\ndef first():\n    return target()\n\ndef second():\n    return target()\n",
	}
	perFile := unrelatedCalls / paddingFiles
	extra := unrelatedCalls % paddingFiles
	for i := range paddingFiles {
		n := perFile
		if i < extra {
			n++
		}
		var body strings.Builder
		body.WriteString("from lib import noise\n\ndef run():\n")
		if n == 0 {
			body.WriteString("    return 0\n")
		} else {
			for range n {
				body.WriteString("    noise()\n")
			}
			body.WriteString("    return 1\n")
		}
		w[fmt.Sprintf("pad/f%02d.py", i)] = body.String()
	}
	return w
}

// A7: For callee = 'q', the count of call rows built equals the count returned
// across fixtures whose other calls vary from 0 to 10,000, and the invocation
// peak stays stable to within one file's sites.
func TestCalleeScopedBuildsOnlyMatchingRows(t *testing.T) {
	const target = "lib.target"
	counts := []int{0, 100, 1000, 10000}
	var warmHeldBaseline, warmPeakBaseline, coldPeakBaseline int64
	for idx, unrelated := range counts {
		w := buildCalleeScaleWorkspace(unrelated)

		coldCache := graph.NewCacheWithBudget(nil)
		coldBudget := &peakBudget{}
		coldSrc := graph.NewSourceWithBudget(coldCache, snapshotView{workspace: w, rootID: "a7", snapID: "1"}, New(), coldBudget)
		coldSnap, err := coldSrc.LoadCallee(t.Context(), []string{"calls"}, target)
		testutil.FailErr(t, fmt.Sprintf("cold LoadCallee(%d)", unrelated), err)
		coldHeld, coldPeak := coldBudget.snapshot()
		coldBuilt := coldSrc.CallRowsBuilt()
		coldReturned := uint64(len(coldSnap.Tables["calls"]))
		if coldReturned != 2 || coldBuilt != coldReturned {
			t.Fatalf("unrelated=%d cold: built=%d returned=%d want=2", unrelated, coldBuilt, coldReturned)
		}

		warmBudget := &peakBudget{}
		warmSrc := graph.NewSourceWithBudget(coldCache, snapshotView{workspace: w, rootID: "a7", snapID: "1"}, New(), warmBudget)
		warmSnap, err := warmSrc.LoadCallee(t.Context(), []string{"calls"}, target)
		testutil.FailErr(t, fmt.Sprintf("warm LoadCallee(%d)", unrelated), err)
		warmHeld, warmPeak := warmBudget.snapshot()
		warmBuilt := warmSrc.CallRowsBuilt()
		warmReturned := uint64(len(warmSnap.Tables["calls"]))
		if warmReturned != 2 || warmBuilt != warmReturned {
			t.Fatalf("unrelated=%d warm: built=%d returned=%d want=2", unrelated, warmBuilt, warmReturned)
		}

		fullSnap, err := warmSrc.Load(t.Context(), []string{"calls"})
		testutil.FailErr(t, fmt.Sprintf("full Load(%d)", unrelated), err)
		var expected [][]any
		for _, row := range fullSnap.Tables["calls"] {
			if row[1] == target {
				expected = append(expected, row)
			}
		}
		if !reflect.DeepEqual(warmSnap.Tables["calls"], expected) {
			t.Fatalf("unrelated=%d: callee rows %v != filtered full %v", unrelated, warmSnap.Tables["calls"], expected)
		}
		if uint64(len(fullSnap.Tables["calls"])) != uint64(unrelated+2) {
			t.Fatalf("unrelated=%d: full calls=%d want=%d", unrelated, len(fullSnap.Tables["calls"]), unrelated+2)
		}

		testutil.FailErr(t, "close warmSrc", warmSrc.Close())
		testutil.FailErr(t, "close coldSrc", coldSrc.Close())
		coldCache.Close()

		if idx == 0 {
			warmHeldBaseline = warmHeld
			warmPeakBaseline = warmPeak
			coldPeakBaseline = coldPeak
		} else {
			if warmHeld != warmHeldBaseline || coldHeld != warmHeldBaseline {
				t.Fatalf("unrelated=%d: steady-state held bytes drifted: warm=%d cold=%d want=%d", unrelated, warmHeld, coldHeld, warmHeldBaseline)
			}
			// Warm readSummaryHit transiently reserves one file's scratchBytes;
			// cold parse reserves up to one file's parse scratch. Neither grows
			// with total project calls (10,000 calls would add >10 MiB if rows were built).
			const oneFileWarmCeiling = 512 << 10
			if warmPeak-warmPeakBaseline > oneFileWarmCeiling {
				t.Fatalf("unrelated=%d: warm peak=%d exceeded baseline=%d by %d (> %d)", unrelated, warmPeak, warmPeakBaseline, warmPeak-warmPeakBaseline, oneFileWarmCeiling)
			}
			const oneFileColdCeiling = 2 << 20
			if coldPeak-coldPeakBaseline > oneFileColdCeiling {
				t.Fatalf("unrelated=%d: cold peak=%d exceeded baseline=%d by %d (> %d)", unrelated, coldPeak, coldPeakBaseline, coldPeak-coldPeakBaseline, oneFileColdCeiling)
			}
		}
		t.Logf("unrelated=%d built=%d returned=%d warm_held=%d warm_peak=%d cold_peak=%d", unrelated, warmBuilt, warmReturned, warmHeld, warmPeak, coldPeak)
	}
}

// A18: A pinned callee projection keeps its rows and charge intact across
// interleaved callee loads, and releases its charge as soon as its owner
// releases the pin once another callee is most recent.
func TestCalleeScopedPinnedResultSurvivesInterleavedLoad(t *testing.T) {
	w := padWorkspaceTo(workspace{
		"lib.py": "def alpha():\n    return 1\n\ndef beta():\n    return 2\n",
		"use.py": strings.Join([]string{
			"from lib import alpha, beta",
			"def a1(): return alpha()",
			"def a2(): return alpha()",
			"def a3(): return alpha()",
			"def b1(): return beta()",
			"def b2(): return beta()",
			"",
		}, "\n"),
	}, 33)

	cache := graph.NewCacheWithBudget(nil)
	defer cache.Close()
	budget := &peakBudget{}
	src := graph.NewSourceWithBudget(cache, snapshotView{workspace: w, rootID: "a18", snapID: "1"}, New(), budget)
	defer src.Close()

	snapA, err := src.LoadCallee(t.Context(), []string{"calls"}, "lib.alpha")
	testutil.FailErr(t, "load alpha", err)
	if snapA.Retain == nil {
		t.Fatal("callee-scoped snapshot missing Retain callback")
	}
	releaseA := snapA.Retain()
	rowsA := snapA.Tables["calls"]
	if len(rowsA) != 3 {
		t.Fatalf("expected 3 rows for lib.alpha, got %d", len(rowsA))
	}
	firstA := slices.Clone(rowsA[0])
	heldWithAOnly, _ := budget.snapshot()

	// Interleaved load for another callee while A is still pinned.
	snapB, err := src.LoadCallee(t.Context(), []string{"calls"}, "lib.beta")
	testutil.FailErr(t, "load beta", err)
	if len(snapB.Tables["calls"]) != 2 {
		t.Fatalf("expected 2 rows for lib.beta, got %d", len(snapB.Tables["calls"]))
	}
	heldWithAAndB, _ := budget.snapshot()
	if heldWithAAndB != heldWithAOnly+2*1024 {
		t.Fatalf("expected A (3*1024) + B (2*1024) both charged: A-only=%d A+B=%d", heldWithAOnly, heldWithAAndB)
	}

	// Resume reading A's remaining rows after B ran.
	gotCallersA := []any{firstA[0]}
	for _, row := range rowsA[1:] {
		if len(row) < 2 || row[1] != "lib.alpha" {
			t.Fatalf("pinned row A corrupted after interleaved load B: %v", row)
		}
		gotCallersA = append(gotCallersA, row[0])
	}
	wantCallersA := []any{"use.a1", "use.a2", "use.a3"}
	if !reflect.DeepEqual(gotCallersA, wantCallersA) {
		t.Fatalf("resumed A callers=%v want=%v", gotCallersA, wantCallersA)
	}

	// Release A's pin: A is no longer most recent, so its 3*1024 charge drops immediately.
	releaseA()
	heldAfterReleaseA, _ := budget.snapshot()
	if heldAfterReleaseA != heldWithAAndB-3*1024 {
		t.Fatalf("releasing A did not free its 3*1024 charge: before=%d after=%d", heldWithAAndB, heldAfterReleaseA)
	}
	if built := src.CallRowsBuilt(); built != 5 {
		t.Fatalf("expected 5 built call rows (3 alpha + 2 beta), got %d", built)
	}
}

// A18: Two aliases of calls with different callees in one statement, qualified
// names sharing a last segment, bound parameter changed between executions,
// whole-project coverage when 0 rows match, and < 32 files path unchanged.
func TestCalleeScopedAliasesSharedSuffixBoundParamsAndCoverage(t *testing.T) {
	base := workspace{
		"pkg_a.py": "def run():\n    return 1\n",
		"pkg_b.py": "def run():\n    return 2\n",
		"use.py":   "from pkg_a import run as ra\nfrom pkg_b import run as rb\n\ndef c1(): return ra()\ndef c2(): return rb()\n",
	}

	for _, fileCount := range []int{31, 33} {
		t.Run(fmt.Sprintf("files_%d", fileCount), func(t *testing.T) {
			w := padWorkspaceTo(base, fileCount)
			c := managed(t, w)

			if got := c.query(t, "SELECT caller, callee FROM calls WHERE callee='pkg_a.run' ORDER BY 1;", 0); got != "use.c1|pkg_a.run\n" {
				t.Fatalf("pkg_a.run: got %q", got)
			}
			if got := c.query(t, "SELECT caller, callee FROM calls WHERE callee='pkg_b.run' ORDER BY 1;", 0); got != "use.c2|pkg_b.run\n" {
				t.Fatalf("pkg_b.run: got %q", got)
			}

			joinSQL := "SELECT a.caller, a.callee, b.caller, b.callee FROM calls a JOIN calls b ON a.path = b.path WHERE a.callee='pkg_a.run' AND b.callee='pkg_b.run';"
			if got := c.query(t, joinSQL, 0); got != "use.c1|pkg_a.run|use.c2|pkg_b.run\n" {
				t.Fatalf("two-alias join: got %q", got)
			}

			reader, err := shell.OpenReader(t.Context(), shell.Invocation{Broker: c.broker, Budget: c, Args: []string{"/db/sample.db"}})
			testutil.FailErr(t, "open reader", err)
			defer reader.Close()
			for _, tc := range []struct {
				param string
				want  [][]any
			}{
				{"pkg_a.run", [][]any{{"use.c1", "pkg_a.run"}}},
				{"pkg_b.run", [][]any{{"use.c2", "pkg_b.run"}}},
				{"pkg_a.nonexistent", nil},
				{"pkg_a.run", [][]any{{"use.c1", "pkg_a.run"}}},
			} {
				cur, err := reader.Execute("SELECT caller, callee FROM calls WHERE callee=? ORDER BY 1", shell.Parameters{Positional: []any{tc.param}})
				testutil.FailErr(t, "execute "+tc.param, err)
				var got [][]any
				for {
					row, err := cur.Next()
					testutil.FailErr(t, "next "+tc.param, err)
					if row == nil {
						break
					}
					got = append(got, row)
				}
				testutil.FailErr(t, "close cursor "+tc.param, cur.Close())
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("param=%q: got %v want %v", tc.param, got, tc.want)
				}
			}

			cache := graph.NewCacheWithBudget(nil)
			defer cache.Close()
			src := graph.NewSourceWithBudget(cache, snapshotView{workspace: w, rootID: "a18-cov", snapID: "1"}, New(), nil)
			defer src.Close()
			zeroSnap, err := src.LoadCallee(t.Context(), []string{"calls"}, "pkg_a.nonexistent")
			testutil.FailErr(t, "zero-match LoadCallee", err)
			if fileCount >= 32 {
				if len(zeroSnap.Tables["calls"]) != 0 || src.CallRowsBuilt() != 0 {
					t.Fatalf("zero-match summary: rows=%d built=%d", len(zeroSnap.Tables["calls"]), src.CallRowsBuilt())
				}
			} else {
				if src.CallRowsBuilt() != 2 {
					t.Fatalf("under-32 full path should build all 2 calls, got %d", src.CallRowsBuilt())
				}
			}
			coveredCalls := 0
			for _, row := range zeroSnap.Tables["coverage"] {
				if row[1] == "calls" {
					coveredCalls++
				}
			}
			if coveredCalls != fileCount {
				t.Fatalf("zero-match coverage covered %d files, want whole project %d", coveredCalls, fileCount)
			}
		})
	}

	t.Run("zero_match_incomplete_project", func(t *testing.T) {
		w := padWorkspaceTo(workspace{
			"pkg_a.py":  "def run():\n    return 1\n",
			"broken.py": "def bad():\n    return unknown_fn()\n",
		}, 33)
		c := managed(t, w)
		if got := c.query(t, "SELECT caller, callee FROM calls WHERE callee='pkg_a.nonexistent';", 3); got != "" {
			t.Fatalf("expected empty rows with partial status 3, got %q", got)
		}
		reader, err := shell.OpenReader(t.Context(), shell.Invocation{Broker: c.broker, Budget: c, Args: []string{"/db/sample.db"}})
		testutil.FailErr(t, "open reader", err)
		defer reader.Close()
		_, err = reader.Execute("SELECT caller FROM calls WHERE callee=?", shell.Parameters{Positional: []any{"pkg_a.nonexistent"}})
		if !errors.Is(err, shell.ErrPartial) {
			t.Fatalf("expected ErrPartial for 0-match query over incomplete project, got %v", err)
		}
	})
}

// Preserves every site's coverage and unknown_result_use diagnostics under
// matching, unrelated, and no-match callee names, and rolls back atomically
// when the separate diagnostic charge is refused.
func TestCalleeScopedPreservesCoverageAndDiagnostics(t *testing.T) {
	w := padWorkspaceTo(workspace{
		"unknown_use.py": "f(def f())\n",
		"other.py":       "def h():\n    return 1\n\ndef caller():\n    return h()\n",
	}, 33)
	parser := unknownResultUseParser{base: New(), targetPath: "unknown_use.py"}

	cache := graph.NewCacheWithBudget(nil)
	defer cache.Close()
	fullSrc := graph.NewSourceWithBudget(cache, snapshotView{workspace: w, rootID: "cov-diag", snapID: "1"}, parser, nil)
	defer fullSrc.Close()
	fullSnap, err := fullSrc.Load(t.Context(), []string{"calls"})
	testutil.FailErr(t, "full load", err)

	for _, tc := range []struct {
		label    string
		callee   string
		wantRows int
	}{
		{"matching", "unknown_use.f", 1},
		{"unrelated", "other.h", 1},
		{"no_match", "missing.target", 0},
	} {
		t.Run(tc.label, func(t *testing.T) {
			src := graph.NewSourceWithBudget(cache, snapshotView{workspace: w, rootID: "cov-diag", snapID: "1"}, parser, nil)
			defer src.Close()
			snap, err := src.LoadCallee(t.Context(), []string{"calls"}, tc.callee)
			testutil.FailErr(t, "LoadCallee "+tc.label, err)
			if len(snap.Tables["calls"]) != tc.wantRows || src.CallRowsBuilt() != uint64(tc.wantRows) {
				t.Fatalf("%s: rows=%d built=%d want=%d", tc.label, len(snap.Tables["calls"]), src.CallRowsBuilt(), tc.wantRows)
			}
			if !reflect.DeepEqual(snap.Tables["coverage"], fullSnap.Tables["coverage"]) {
				t.Fatalf("%s: coverage mismatch\ngot:  %v\nwant: %v", tc.label, snap.Tables["coverage"], fullSnap.Tables["coverage"])
			}
			if !reflect.DeepEqual(snap.Tables["diagnostics"], fullSnap.Tables["diagnostics"]) {
				t.Fatalf("%s: diagnostics mismatch\ngot:  %v\nwant: %v", tc.label, snap.Tables["diagnostics"], fullSnap.Tables["diagnostics"])
			}
			foundIncomplete := false
			for _, row := range snap.Tables["coverage"] {
				if row[0] == "unknown_use.py" && row[1] == "calls" && row[2] == int64(0) {
					foundIncomplete = true
				}
			}
			if !foundIncomplete {
				t.Fatalf("%s: expected unknown_use.py calls coverage to remain incomplete (complete=0)", tc.label)
			}
		})
	}

	t.Run("diagnostic_charge_rollback", func(t *testing.T) {
		probeBudget := &countingBudget{}
		probeSrc := graph.NewSourceWithBudget(cache, snapshotView{workspace: w, rootID: "cov-diag", snapID: "1"}, parser, probeBudget)
		_, err := probeSrc.LoadCallee(t.Context(), []string{"calls"}, "missing.target")
		testutil.FailErr(t, "probe LoadCallee", err)
		diagCall := probeBudget.last256Call()
		if diagCall == 0 {
			t.Fatal("expected a separate 256-byte diagnostic charge during zero-match LoadCallee")
		}
		testutil.FailErr(t, "close probe", probeSrc.Close())

		refuseDiag := &countingBudget{failAt: diagCall}
		tightSrc := graph.NewSourceWithBudget(cache, snapshotView{workspace: w, rootID: "cov-diag", snapID: "1"}, parser, refuseDiag)
		defer tightSrc.Close()
		snap, err := tightSrc.LoadCallee(t.Context(), []string{"calls"}, "missing.target")
		if err != nil {
			t.Fatalf("expected file-level rollback rather than load error, got %v", err)
		}
		if !refuseDiag.failed {
			t.Fatal("expected injected diagnostic charge refusal to trigger")
		}
		var sawResourceLimit, sawUnknownUse bool
		for _, row := range snap.Tables["diagnostics"] {
			if row[4] == "unknown_use.py" && row[0] == "resource_limit" {
				sawResourceLimit = true
			}
			if row[4] == "unknown_use.py" && row[0] == "unknown_result_use" {
				sawUnknownUse = true
			}
		}
		if !sawResourceLimit || sawUnknownUse {
			t.Fatalf("expected atomic rollback to resource_limit without unknown_result_use: sawResourceLimit=%t sawUnknownUse=%t diags=%v", sawResourceLimit, sawUnknownUse, snap.Tables["diagnostics"])
		}
	})
}

type countingBudget struct {
	mu      sync.Mutex
	calls   int
	last256 int
	failAt  int
	failed  bool
}

func (b *countingBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls++
	if n == 256 {
		b.last256 = b.calls
	}
	if b.failAt > 0 && b.calls == b.failAt {
		b.failed = true
		return nil, graph.ErrLimit
	}
	return func() {}, nil
}

func (b *countingBudget) last256Call() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.last256
}
