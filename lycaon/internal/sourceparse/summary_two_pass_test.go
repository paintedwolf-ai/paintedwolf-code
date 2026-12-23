package sourceparse

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A8: After pass 1 (and after definitions-only or calls loads), the cache holds
// zero pinned summaries, and a definitions-only demand has no pass 2.
func TestSummaryExportIndexLeavesZeroPinnedSummaries(t *testing.T) {
	w := padWorkspaceTo(workspace{
		"lib.py": "def helper():\n    return 1\n",
		"app.py": "from lib import helper\n\ndef run():\n    return helper()\n",
	}, 34)

	t.Run("definitions_only_has_no_pass2_and_zero_pins", func(t *testing.T) {
		cache := graph.NewCacheWithBudget(nil)
		defer cache.Close()
		budget := &peakBudget{}
		src := graph.NewSourceWithBudget(cache, snapshotView{workspace: w, rootID: "a8-defs", snapID: "1"}, New(), budget)

		snap, err := src.Load(t.Context(), []string{"definitions"})
		testutil.FailErr(t, "load definitions", err)
		if len(snap.Tables["definitions"]) == 0 {
			t.Fatal("expected definition rows")
		}
		stats := cache.Stats()
		if stats.ModulePinned != 0 {
			t.Fatalf("expected 0 pinned summaries after definitions load, got %d", stats.ModulePinned)
		}
		if stats.ModuleHits != 0 || stats.ModuleRebuilds != 0 {
			t.Fatalf("definitions-only load must not run pass 2: hits=%d rebuilds=%d misses=%d", stats.ModuleHits, stats.ModuleRebuilds, stats.ModuleMisses)
		}
		if stats.ModuleMisses != uint64(len(w)) {
			t.Fatalf("expected %d pass-1 misses, got %d", len(w), stats.ModuleMisses)
		}
		testutil.FailErr(t, "close source", src.Close())
		if held, _ := budget.snapshot(); held != 0 {
			t.Fatalf("budget leaked after close: held=%d", held)
		}
	})

	t.Run("calls_load_leaves_zero_pins_between_passes_and_after", func(t *testing.T) {
		cache := graph.NewCacheWithBudget(nil)
		defer cache.Close()
		budget := &peakBudget{}
		src := graph.NewSourceWithBudget(cache, snapshotView{workspace: w, rootID: "a8-calls", snapID: "1"}, New(), budget)

		snap, err := src.Load(t.Context(), []string{"calls"})
		testutil.FailErr(t, "load calls", err)
		if len(snap.Tables["calls"]) == 0 {
			t.Fatal("expected call rows")
		}
		stats := cache.Stats()
		if stats.ModulePinned != 0 {
			t.Fatalf("expected 0 pinned summaries after calls load, got %d", stats.ModulePinned)
		}
		if stats.ModulePinnedPeak > int64(graph.MaxWorkers) {
			t.Fatalf("peak pinned summaries %d exceeded MaxWorkers %d", stats.ModulePinnedPeak, graph.MaxWorkers)
		}
		if stats.ModuleHits != uint64(len(w)) || stats.ModuleRebuilds != 0 {
			t.Fatalf("warm pass 2 should hit all %d cached summaries without rebuilds: hits=%d rebuilds=%d", len(w), stats.ModuleHits, stats.ModuleRebuilds)
		}
		held, peak := budget.snapshot()
		t.Logf("a8 calls fixture (%d files): held=%d peak=%d pinned=%d pinned_peak=%d", len(w), held, peak, stats.ModulePinned, stats.ModulePinnedPeak)
		testutil.FailErr(t, "close source", src.Close())
		if held, _ := budget.snapshot(); held != 0 {
			t.Fatalf("budget leaked after close: held=%d", held)
		}
	})
}

// A9: Sizing the per-root cache account so every summary is evicted between
// pass 1 and pass 2 produces identical rows to no eviction, and cold equals warm.
func TestSummaryForcedEvictionRebuildIsInvisible(t *testing.T) {
	w := padWorkspaceTo(workspace{
		"lib.py": "def helper():\n    return 1\n",
		"app.py": "from lib import helper\n\ndef run():\n    return helper()\n",
	}, 34)
	view := snapshotView{workspace: w, rootID: "a9", snapID: "1"}

	// Baseline with ample cache budget (zero evictions, zero pass-2 rebuilds).
	ampleCache := graph.NewCacheWithBudget(nil)
	defer ampleCache.Close()
	ampleSrc := graph.NewSourceWithBudget(ampleCache, view, New(), nil)
	ampleSnap, err := ampleSrc.Load(t.Context(), []string{"calls", "definitions"})
	testutil.FailErr(t, "ample load", err)
	ampleStats := ampleCache.Stats()
	if ampleStats.ModuleEvicted != 0 || ampleStats.ModuleRebuilds != 0 || ampleStats.ModulePinned != 0 {
		t.Fatalf("ample baseline unexpected stats: %+v", ampleStats)
	}
	testutil.FailErr(t, "close ample", ampleSrc.Close())

	// Forced eviction: cap the cache budget so at most one summary fits at a time.
	// Every summary is evicted before pass 2 reads it and must be rebuilt.
	const tightCacheLimit = 32 << 10
	evictBudget := &capped{limit: tightCacheLimit}
	evictCache := graph.NewCacheWithBudget(evictBudget)
	defer evictCache.Close()

	coldSrc := graph.NewSourceWithBudget(evictCache, view, New(), nil)
	coldSnap, err := coldSrc.Load(t.Context(), []string{"calls", "definitions"})
	testutil.FailErr(t, "evicted cold load", err)
	coldStats := evictCache.Stats()
	if coldStats.ModulePinned != 0 {
		t.Fatalf("evicted cold load left %d pinned summaries", coldStats.ModulePinned)
	}
	if coldStats.ModuleEvicted < uint64(len(w)) {
		t.Fatalf("expected forced eviction (>=%d), got evicted=%d", len(w), coldStats.ModuleEvicted)
	}
	if coldStats.ModuleRebuilds != uint64(len(w)) {
		t.Fatalf("expected every file (%d) rebuilt in pass 2, got rebuilds=%d", len(w), coldStats.ModuleRebuilds)
	}
	if !reflect.DeepEqual(coldSnap.Tables["calls"], ampleSnap.Tables["calls"]) {
		t.Fatalf("evicted cold calls diverged from ample baseline")
	}
	if !reflect.DeepEqual(coldSnap.Tables["definitions"], ampleSnap.Tables["definitions"]) {
		t.Fatalf("evicted cold definitions diverged from ample baseline")
	}
	testutil.FailErr(t, "close cold", coldSrc.Close())

	// Warm run on the same cache must also match cold and ample identically.
	warmSrc := graph.NewSourceWithBudget(evictCache, view, New(), nil)
	warmSnap, err := warmSrc.Load(t.Context(), []string{"calls", "definitions"})
	testutil.FailErr(t, "evicted warm load", err)
	if !reflect.DeepEqual(warmSnap.Tables["calls"], coldSnap.Tables["calls"]) || !reflect.DeepEqual(warmSnap.Tables["definitions"], coldSnap.Tables["definitions"]) {
		t.Fatalf("evicted warm diverged from cold")
	}
	testutil.FailErr(t, "close warm", warmSrc.Close())
	t.Logf("a9 forced eviction (%d files): evicted=%d rebuilds=%d pinned=%d", len(w), coldStats.ModuleEvicted, coldStats.ModuleRebuilds, coldStats.ModulePinned)
}

type mutatingReadView struct {
	snapshotView
	mu         sync.Mutex
	targetPath string
	readCount  int
	afterFirst string
}

func (v *mutatingReadView) Read(ctx context.Context, f graph.File) ([]byte, error) {
	v.mu.Lock()
	if f.Path == v.targetPath {
		v.readCount++
		if v.readCount >= 2 {
			body := v.afterFirst
			v.mu.Unlock()
			return []byte(body), nil
		}
	}
	v.mu.Unlock()
	return v.snapshotView.Read(ctx, f)
}

// A19: A file whose bytes change between pass 1 and pass 2 is left out of calls
// with source_changed, its pass 1 exports stay for other callers, and no row
// mixes its two versions.
func TestSummaryPass2DigestChangeIsolatesFile(t *testing.T) {
	w := padWorkspaceTo(workspace{
		"lib.py":  "def helper():\n    return 1\n\ndef self_call():\n    return helper()\n",
		"user.py": "from lib import helper\n\ndef use():\n    return helper()\n",
	}, 34)

	mv := &mutatingReadView{
		snapshotView: snapshotView{workspace: w, rootID: "a19-chg", snapID: "1"},
		targetPath:   "lib.py",
		afterFirst:   "def helper():\n    return 2\n\ndef v2_only():\n    return helper()\n",
	}

	// Force eviction between passes so pass 2 re-reads lib.py from the view.
	cache := graph.NewCacheWithBudget(&capped{limit: 32 << 10})
	defer cache.Close()
	src := graph.NewSourceWithBudget(cache, mv, New(), nil)
	defer src.Close()

	snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
	testutil.FailErr(t, "load with pass-2 digest change", err)

	// user.py must still resolve its call to lib.helper using lib.py's pass-1 exports.
	var sawUserCall, sawLibCall bool
	for _, row := range snap.Tables["calls"] {
		if row[2] == "user.py" && row[1] == "lib.helper" {
			sawUserCall = true
		}
		if row[2] == "lib.py" {
			sawLibCall = true
		}
	}
	if !sawUserCall {
		t.Fatalf("user.py lost its call to lib.helper; pass-1 exports must remain after pass-2 source_changed")
	}
	if sawLibCall {
		t.Fatalf("lib.py emitted calls rows despite digest change between passes")
	}

	// lib.py must have a source_changed diagnostic on calls.
	var sawSourceChanged bool
	for _, row := range snap.Tables["diagnostics"] {
		if row[0] == "source_changed" && row[2] == "calls" && row[4] == "lib.py" {
			sawSourceChanged = true
		}
	}
	if !sawSourceChanged {
		t.Fatalf("expected source_changed diagnostic for lib.py on calls, got %v", snap.Tables["diagnostics"])
	}
	if stats := cache.Stats(); stats.ModulePinned != 0 {
		t.Fatalf("expected 0 pinned summaries, got %d", stats.ModulePinned)
	}
}

type pass2FailBudget struct {
	inner     peakBudget
	triggerOn *atomic.Bool
	failOnce  atomic.Bool
}

func (b *pass2FailBudget) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	if b.triggerOn.Load() && b.failOnce.CompareAndSwap(false, true) {
		return nil, graph.ErrLimit
	}
	return b.inner.Reserve(ctx, root, n)
}

// A19: A pass-2 failure for one file leaves every other file's rows unchanged
// and keeps the failed file's pass-1 exports intact.
func TestSummaryPass2ErrLimitLeavesOtherFilesUnchanged(t *testing.T) {
	w := padWorkspaceTo(workspace{
		"a_lib.py": "def helper():\n    return 1\n\ndef self_call():\n    return helper()\n",
		"z_use.py": "from a_lib import helper\n\ndef use():\n    return helper()\n",
	}, 34)
	view := snapshotView{workspace: w, rootID: "a19-p2", snapID: "1"}

	// A callee nobody calls builds the index calls reads too. Then trigger one
	// ErrLimit on the first file (a_lib.py) during pass 2 for calls.
	cache := graph.NewCacheWithBudget(&capped{limit: 32 << 10})
	defer cache.Close()
	var arm atomic.Bool
	budget := &pass2FailBudget{triggerOn: &arm}
	src := graph.NewSourceWithBudget(cache, view, New(), budget)
	defer src.Close()

	_, err := src.LoadCallee(t.Context(), []string{"calls"}, "a_lib.nobody")
	testutil.FailErr(t, "pass 1", err)
	arm.Store(true)

	snap, err := src.Load(t.Context(), []string{"calls"})
	testutil.FailErr(t, "pass 2 calls with one ErrLimit", err)

	var sawUserCall, sawLibCall bool
	for _, row := range snap.Tables["calls"] {
		if row[2] == "z_use.py" && row[1] == "a_lib.helper" {
			sawUserCall = true
		}
		if row[2] == "a_lib.py" {
			sawLibCall = true
		}
	}
	if !sawUserCall {
		t.Fatal("z_use.py call to a_lib.helper was lost after a_lib.py failed pass 2")
	}
	if sawLibCall {
		t.Fatal("a_lib.py emitted calls despite ErrLimit in pass 2")
	}
	om := omissionReasonsByPath(t, snap)
	if om["a_lib.py"] != "resource_limit" {
		t.Fatalf("expected resource_limit omission for a_lib.py, got %v", om)
	}
}

// Measure retained heap memory per inventory file over all 44 grammar samples
// (listing + source + export-index bookkeeping) so the up-front per-file charge
// is grounded in empirical measurement.
func TestMeasurePerFileInventoryBookkeeping(t *testing.T) {
	const copies = 20 // 20 * 44 = 880 files across all grammars
	w := workspace{}
	for c := range copies {
		for _, s := range grammar.Samples {
			w[fmt.Sprintf("g%02d/%s/%s", c, s.Lang, s.Path)] = s.Text
		}
	}
	totalFiles := len(w)

	// Measure live heap before and after building a definitions-only summary
	// inventory (retaining listing + Source + summaryView export index).
	cache := graph.NewCacheWithBudget(nil)
	defer cache.Close()
	budget := &peakBudget{}
	view := snapshotView{workspace: w, rootID: "measure", snapID: "1"}

	// Warm cache first so cache memory is excluded from the Source heap delta.
	warmSrc := graph.NewSourceWithBudget(cache, view, New(), nil)
	_, err := warmSrc.Load(t.Context(), []string{"calls"})
	testutil.FailErr(t, "warm cache", err)
	testutil.FailErr(t, "close warmSrc", warmSrc.Close())

	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	src := graph.NewSourceWithBudget(cache, view, New(), budget)
	// LoadCallee for a nonexistent name builds pass 1 export index + 0 call rows,
	// so held heap is purely listing + Source + export index (no call rows).
	_, err = src.LoadCallee(t.Context(), []string{"calls"}, "__nonexistent__")
	testutil.FailErr(t, "measure LoadCallee", err)

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	held, peak := budget.snapshot()
	var heapDelta int64
	if after.HeapAlloc > before.HeapAlloc {
		heapDelta = int64(after.HeapAlloc - before.HeapAlloc)
	}
	perFileHeap := float64(heapDelta) / float64(totalFiles)
	perFileCharged := float64(held) / float64(totalFiles)
	t.Logf("grammar_samples=%d total_files=%d heap_delta=%d bytes (%.1f B/file) charged_held=%d (%.1f B/file) charged_peak=%d",
		len(grammar.Samples), totalFiles, heapDelta, perFileHeap, held, perFileCharged, peak)

	runtime.KeepAlive(src)
	testutil.FailErr(t, "close measure src", src.Close())
}

// Demand-order and failure-mode invariants across calls -> definitions,
// combined -> definitions, and callee -> combined under forced eviction,
// digest movement, and pass-2 rebuild refusal.
func TestSummaryDemandOrdersAndPass2RebuildRefusal(t *testing.T) {
	w := padWorkspaceTo(workspace{
		"a_lib.py": "def helper():\n    return 1\n\ndef self_call():\n    return helper()\n",
		"z_use.py": "from a_lib import helper\n\ndef use():\n    return helper()\n",
	}, 34)
	view := snapshotView{workspace: w, rootID: "d255-order", snapID: "1"}

	// Reference cold definitions and combined snapshots.
	refCache := graph.NewCacheWithBudget(nil)
	defer refCache.Close()
	refDefSrc := graph.NewSourceWithBudget(refCache, view, New(), nil)
	refDefs, err := refDefSrc.Load(t.Context(), []string{"definitions"})
	testutil.FailErr(t, "ref definitions", err)
	testutil.FailErr(t, "close refDefSrc", refDefSrc.Close())

	refBothSrc := graph.NewSourceWithBudget(refCache, view, New(), nil)
	refBoth, err := refBothSrc.Load(t.Context(), []string{"calls", "definitions"})
	testutil.FailErr(t, "ref combined", err)
	testutil.FailErr(t, "close refBothSrc", refBothSrc.Close())

	// 1. calls -> definitions under forced eviction produces identical
	// definitions, coverage, and diagnostics without counting pass-2 rebuilds.
	t.Run("calls_then_definitions_under_eviction", func(t *testing.T) {
		cache := graph.NewCacheWithBudget(&capped{limit: 32 << 10})
		defer cache.Close()
		src := graph.NewSourceWithBudget(cache, view, New(), nil)
		defer src.Close()

		_, err := src.Load(t.Context(), []string{"calls"})
		testutil.FailErr(t, "calls first", err)
		before := cache.Stats()

		defsSnap, err := src.Load(t.Context(), []string{"definitions"})
		testutil.FailErr(t, "definitions second", err)
		after := cache.Stats()
		if after.ModulePinned != 0 {
			t.Fatalf("pinned summaries leaked: %d", after.ModulePinned)
		}
		if after.ModuleRebuilds != before.ModuleRebuilds {
			t.Fatalf("definitions-only load after calls must not increment pass-2 rebuilds: before=%d after=%d", before.ModuleRebuilds, after.ModuleRebuilds)
		}
		if !reflect.DeepEqual(defsSnap.Tables["definitions"], refDefs.Tables["definitions"]) {
			t.Fatalf("calls->definitions rows diverged from cold definitions")
		}
		if !reflect.DeepEqual(defsSnap.Tables["coverage"], refDefs.Tables["coverage"]) {
			t.Fatalf("calls->definitions coverage diverged from cold definitions")
		}
	})

	// 2. combined -> definitions under forced eviction produces identical
	// definitions and coverage.
	t.Run("combined_then_definitions_under_eviction", func(t *testing.T) {
		cache := graph.NewCacheWithBudget(&capped{limit: 32 << 10})
		defer cache.Close()
		src := graph.NewSourceWithBudget(cache, view, New(), nil)
		defer src.Close()

		_, err := src.Load(t.Context(), []string{"calls", "definitions"})
		testutil.FailErr(t, "combined first", err)
		defsSnap, err := src.Load(t.Context(), []string{"definitions"})
		testutil.FailErr(t, "definitions second", err)
		if !reflect.DeepEqual(defsSnap.Tables["definitions"], refDefs.Tables["definitions"]) || !reflect.DeepEqual(defsSnap.Tables["coverage"], refDefs.Tables["coverage"]) {
			t.Fatalf("combined->definitions diverged from cold definitions")
		}
	})

	// 3. callee -> combined under forced eviction and digest movement records
	// both definitions and calls source_changed gaps cleanly (never silently
	// omitting definitions).
	t.Run("callee_then_combined_with_digest_change", func(t *testing.T) {
		mv := &mutatingReadView{
			snapshotView: snapshotView{workspace: w, rootID: "d255-cc", snapID: "1"},
			targetPath:   "a_lib.py",
			afterFirst:   "def helper():\n    return 99\n",
		}
		cache := graph.NewCacheWithBudget(&capped{limit: 32 << 10})
		defer cache.Close()
		src := graph.NewSourceWithBudget(cache, mv, New(), nil)
		defer src.Close()

		// First load callee (reads a_lib.py once in pass 1, then a_lib.py mutates on pass 2).
		_, err := src.LoadCallee(t.Context(), []string{"calls"}, "a_lib.helper")
		testutil.FailErr(t, "callee first", err)

		// Now load combined (definitions + calls): a_lib.py has moved digest, so
		// both definitions and calls must carry source_changed diagnostics for a_lib.py.
		bothSnap, err := src.Load(t.Context(), []string{"calls", "definitions"})
		testutil.FailErr(t, "combined second", err)

		var sawDefChanged, sawCallChanged bool
		for _, row := range bothSnap.Tables["diagnostics"] {
			if row[0] == "source_changed" && row[4] == "a_lib.py" {
				if row[2] == "definitions" {
					sawDefChanged = true
				}
				if row[2] == "calls" {
					sawCallChanged = true
				}
			}
		}
		if !sawDefChanged || !sawCallChanged {
			t.Fatalf("callee->combined digest change must record source_changed on both definitions and calls: def=%t call=%t diags=%v", sawDefChanged, sawCallChanged, bothSnap.Tables["diagnostics"])
		}
		// A call into the changed file resolves or its file says it is incomplete.
		var sawUserCall bool
		for _, row := range bothSnap.Tables["calls"] {
			if row[2] == "z_use.py" && row[1] == "a_lib.helper" {
				sawUserCall = true
			}
		}
		for _, row := range bothSnap.Tables["coverage"] {
			if row[0] == "z_use.py" && row[1] == "calls" && row[2] == int64(1) && !sawUserCall {
				t.Fatal("z_use.py claims complete calls without its call to a_lib.helper")
			}
		}
	})

	// 4. Cold combined load where pass-2 rebuild hits ErrLimit keeps valid
	// pass-1 definitions and excludes only that file's calls with resource_limit.
	t.Run("cold_combined_pass2_rebuild_refusal_preserves_definitions", func(t *testing.T) {
		// Evict between pass 1 and pass 2 so pass 2 rebuilds a_lib.py.
		// Fail the first reserve in pass 2 (during readSummaryPass rebuild of a_lib.py).
		cache := graph.NewCacheWithBudget(&capped{limit: 32 << 10})
		defer cache.Close()

		// Measure how many transient Reserve calls happen during pass 1 of a
		// cold combined load by running a probe with the same cache limit.
		probeCache := graph.NewCacheWithBudget(&capped{limit: 32 << 10})
		defer probeCache.Close()
		var pass1Reserves atomic.Int64
		countBudget := &reserveCounterBudget{count: &pass1Reserves}
		probeSrc := graph.NewSourceWithBudget(probeCache, view, New(), countBudget)
		_, err := probeSrc.Load(t.Context(), []string{"definitions"})
		testutil.FailErr(t, "probe pass1 definitions", err)
		testutil.FailErr(t, "close probe", probeSrc.Close())

		// Now run a cold combined load and inject one ErrLimit right after pass 1
		// finishes (the very first Reserve of pass 2 rebuild for a_lib.py).
		failAt := pass1Reserves.Load() + 1
		inject := &failAtReserveBudget{failAt: failAt}
		src := graph.NewSourceWithBudget(cache, view, New(), inject)
		defer src.Close()

		snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
		testutil.FailErr(t, "cold combined with pass-2 rebuild ErrLimit", err)

		// Pass-1 definitions for a_lib.py must be preserved intact!
		if !reflect.DeepEqual(snap.Tables["definitions"], refBoth.Tables["definitions"]) {
			t.Fatalf("pass-2 rebuild refusal dropped valid pass-1 definitions: got %d want %d", len(snap.Tables["definitions"]), len(refBoth.Tables["definitions"]))
		}
		// Only a_lib.py's calls are excluded with resource_limit.
		var sawLibCall, sawUserCall, sawCallLimitDiag, sawDefLimitDiag bool
		for _, row := range snap.Tables["calls"] {
			if row[2] == "a_lib.py" {
				sawLibCall = true
			}
			if row[2] == "z_use.py" && row[1] == "a_lib.helper" {
				sawUserCall = true
			}
		}
		for _, row := range snap.Tables["diagnostics"] {
			if row[0] == "resource_limit" && row[4] == "a_lib.py" {
				if row[2] == "calls" {
					sawCallLimitDiag = true
				}
				if row[2] == "definitions" {
					sawDefLimitDiag = true
				}
			}
		}
		if sawLibCall || !sawUserCall || !sawCallLimitDiag || sawDefLimitDiag {
			t.Fatalf("unexpected pass-2 rebuild refusal state: sawLibCall=%t sawUserCall=%t callDiag=%t defDiag=%t", sawLibCall, sawUserCall, sawCallLimitDiag, sawDefLimitDiag)
		}
	})
}

// In a view that keeps to what it listed, asking for one callee first loses no
// call from the answer that follows, even when every summary is built again.
func TestSummaryCalleeFirstLosesNoPinnedCall(t *testing.T) {
	view := snapshotView{workspace: padWorkspaceTo(workspace{
		"a_lib.py": "def helper():\n    return 1\n",
		"z_use.py": "from a_lib import helper\n\ndef run():\n    return helper()\n",
	}, 34), rootID: "pinned", snapID: "1"}
	both := func(first ...string) map[string][][]any {
		cache := graph.NewCacheWithBudget(&capped{limit: 32 << 10})
		defer cache.Close()
		src := graph.NewSourceWithBudget(cache, view, New(), nil)
		defer src.Close()
		for _, callee := range first {
			_, err := src.LoadCallee(t.Context(), []string{"calls"}, callee)
			testutil.FailErr(t, "callee first", err)
		}
		snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
		testutil.FailErr(t, "calls and definitions", err)
		return snap.Tables
	}
	alone, after := both(), both("a_lib.helper")
	if !slices.ContainsFunc(after["calls"], func(row []any) bool { return row[2] == "z_use.py" && row[1] == "a_lib.helper" }) {
		t.Fatal("z_use.py call to a_lib.helper lost after a callee query")
	}
	if !reflect.DeepEqual(after, alone) {
		t.Fatalf("after a callee query: %v, alone: %v", after, alone)
	}
}

type reserveCounterBudget struct {
	inner peakBudget
	count *atomic.Int64
}

func (b *reserveCounterBudget) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	b.count.Add(1)
	return b.inner.Reserve(ctx, root, n)
}

type failAtReserveBudget struct {
	inner  peakBudget
	calls  atomic.Int64
	failAt int64
}

func (b *failAtReserveBudget) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	if b.calls.Add(1) == b.failAt {
		return nil, graph.ErrLimit
	}
	return b.inner.Reserve(ctx, root, n)
}

// A resolved non-matching call site with unknown_result_use (returned == nil)
// must still mark the file partial and emit its diagnostic under LoadCallee so
// a zero-match callee load cannot appear complete.
func TestCalleeScopedPreservesUnknownResultUseOnNonMatchingSite(t *testing.T) {
	w := padWorkspaceTo(workspace{
		"lib.py": "def other():\n    return 1\n\ndef target():\n    return 2\n",
		"use.py": "from lib import other, target\n\ndef f():\n    return other()\n\ndef g():\n    x = other()\n    return x\n",
	}, 34)
	view := snapshotView{workspace: w, rootID: "d249-uru", snapID: "1"}
	cache := graph.NewCacheWithBudget(nil)
	defer cache.Close()
	src := graph.NewSourceWithBudget(cache, view, New(), nil)
	defer src.Close()

	fullSnap, err := src.Load(t.Context(), []string{"calls"})
	testutil.FailErr(t, "full calls", err)
	scopedSnap, err := src.LoadCallee(t.Context(), []string{"calls"}, "lib.target")
	testutil.FailErr(t, "zero-match callee calls", err)

	countURU := func(diags [][]any) int {
		n := 0
		for _, row := range diags {
			if row[0] == "unknown_result_use" && row[2] == "calls" && row[4] == "use.py" {
				n++
			}
		}
		return n
	}
	fullURU := countURU(fullSnap.Tables["diagnostics"])
	scopedURU := countURU(scopedSnap.Tables["diagnostics"])
	if fullURU != scopedURU {
		t.Fatalf("unknown_result_use count mismatch between full (%d) and zero-match callee (%d)", fullURU, scopedURU)
	}
	if !reflect.DeepEqual(scopedSnap.Tables["coverage"], fullSnap.Tables["coverage"]) {
		t.Fatalf("coverage mismatch between full and zero-match callee")
	}
}
