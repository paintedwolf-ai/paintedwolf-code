package sourceparse

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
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

	// First run pass 1 cleanly by loading definitions only, then trigger one
	// ErrLimit on the first file (a_lib.py) during pass 2 for calls.
	cache := graph.NewCacheWithBudget(&capped{limit: 32 << 10})
	defer cache.Close()
	var arm atomic.Bool
	budget := &pass2FailBudget{triggerOn: &arm}
	src := graph.NewSourceWithBudget(cache, view, New(), budget)
	defer src.Close()

	_, err := src.Load(t.Context(), []string{"definitions"})
	testutil.FailErr(t, "pass 1 definitions", err)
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
