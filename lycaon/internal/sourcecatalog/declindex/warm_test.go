package declindex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
)

func TestWarmCoalescesWhileWorkerOwnsPublication(t *testing.T) {
	m := newTestManager(t)
	root := t.TempDir()
	store, err := m.StoreFor(t.Context(), "k", "p", "r", root)
	testutil.FailErr(t, "open warm store", err)
	t.Cleanup(func() { testutil.FailErr(t, "drain warm store", m.Drain(context.Background())) })
	ext := &testVersionedExtractor{version: "v1"}
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	m.Warm(t.Context(), "k", "p", "r", root, ext, func(context.Context) {
		close(started)
		<-release
	})
	testutil.AwaitClosed(t, "warm worker admitted", started)
	store.mu.Lock()
	done := store.warmDone
	store.mu.Unlock()
	m.Warm(t.Context(), "k", "p", "r", root, ext, func(context.Context) {
		t.Error("second worker ran during active warm")
	})
	store.mu.Lock()
	same := store.warming && done != nil && store.warmDone == done
	store.mu.Unlock()
	if !same {
		t.Fatal("duplicate submission replaced the active worker")
	}
	unblock()
	testutil.AwaitClosed(t, "warm publication complete", done)
	store.mu.Lock()
	warming := store.warming
	store.mu.Unlock()
	if warming {
		t.Fatal("worker completed without releasing the warm slot")
	}
}

func TestBackgroundWarmSkipsResultRows(t *testing.T) {
	m := newTestManager(t)
	root := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a.go"), []byte("DECL function WarmAlpha\nDECL function WarmBeta\n"), 0o600))
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", m.Drain(context.Background())) })

	proof := WatchProof{BootID: "boot-1", Epoch: 1, Opened: 1, Valid: true}
	const rootID = "r-bg-no-rows"
	beforeExamined := declRowsExamined.Count(rootID)

	bgRes, err := m.Enumerate(t.Context(), "k", Query{
		ProjectID:      "p",
		RootID:         rootID,
		RootPath:       root,
		Scope:          Scope{HumanAudience: true, IncludeHidden: true},
		Extractor:      &testVersionedExtractor{version: "v1"},
		WatchState:     func(context.Context) WatchProof { return proof },
		BackgroundWarm: true,
	})
	testutil.FailErr(t, "background warm enumerate", err)
	if bgRes.FilesScanned != 1 || bgRes.RowsExamined != 0 || len(bgRes.Rows) != 0 {
		t.Fatalf("background warm = scanned:%d examined:%d rows:%d, want scanned=1 examined=0 rows=0",
			bgRes.FilesScanned, bgRes.RowsExamined, len(bgRes.Rows))
	}
	if got := declRowsExamined.Count(rootID) - beforeExamined; got != 0 {
		t.Fatalf("background warm examined %d rows, want 0", got)
	}

	warmRes, err := m.Enumerate(t.Context(), "k", Query{
		ProjectID:  "p",
		RootID:     rootID,
		RootPath:   root,
		Scope:      Scope{HumanAudience: true, IncludeHidden: true},
		Extractor:  &testVersionedExtractor{version: "v1"},
		WatchState: func(context.Context) WatchProof { return proof },
		WarmOnly:   true,
	})
	testutil.FailErr(t, "warm query after background warm", err)
	if warmRes.Incomplete || len(warmRes.Rows) != 2 {
		t.Fatalf("warm query = incomplete:%v rows:%v, want 2 rows", warmRes.Incomplete, warmRes.Rows)
	}
}

func TestScanCouldHelpClassifiesReasons(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		incomplete bool
		reasons    []IncompleteReason
		want       bool
	}{
		{"complete", false, nil, false},
		{"warming", true, []IncompleteReason{ReasonWarming}, false},
		{"unproven", true, []IncompleteReason{ReasonUnproven}, false},
		{"parse_error", true, []IncompleteReason{ReasonParseOrReadError}, false},
		{"oversized", true, []IncompleteReason{ReasonFileOversized}, false},
		{"draft_parse_error", true, []IncompleteReason{ReasonDraftParseError}, false},
		{"uncovered", true, []IncompleteReason{ReasonUncovered}, true},
		{"uncovered_file", true, []IncompleteReason{ReasonUncoveredFile}, true},
		{"concurrent_mod", true, []IncompleteReason{ReasonConcurrentModification}, true},
		{"mixed_parse_and_uncovered", true, []IncompleteReason{ReasonParseOrReadError, ReasonUncovered}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := DeclarationResult{Incomplete: tc.incomplete, IncompleteReasons: tc.reasons}
			if got := res.ScanCouldHelp(); got != tc.want {
				t.Fatalf("ScanCouldHelp(%v, %v) = %v, want %v", tc.incomplete, tc.reasons, got, tc.want)
			}
		})
	}
}

func waitWarmForTest(t *testing.T, m *Manager, key string) {
	t.Helper()
	m.mu.Lock()
	store := m.stores[key]
	m.mu.Unlock()
	if store == nil {
		return
	}
	store.mu.Lock()
	var done <-chan struct{}
	if store.warming {
		done = store.warmDone
	}
	store.mu.Unlock()
	if done == nil {
		return
	}
	testutil.AwaitClosed(t, "background warm completes", done)
}

func TestWarmRefusedAdmissionEndsAndNextSearchRecovers(t *testing.T) {
	storeDir := t.TempDir()
	var refuse atomic.Bool
	refuse.Store(true)
	m := NewManager(Host{
		DirPath: func() (string, error) { return storeDir, nil },
		AdmitBackground: func(ctx context.Context, _, _, _ string) (context.Context, func(), error) {
			if refuse.Load() {
				return nil, nil, errors.New("background admission refused")
			}
			return ctx, func() {}, nil
		},
	})
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", m.Drain(context.Background())) })

	root := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a.go"), []byte("DECL function RefusedSym\n"), 0o600))
	ext := &testVersionedExtractor{version: "v1"}
	proof := WatchProof{BootID: "boot-1", Epoch: 1, Opened: 1, Valid: true}

	runWarm := func() {
		m.Warm(t.Context(), "k", "p", "r-refused", root, ext, func(runCtx context.Context) {
			_, _ = m.Enumerate(runCtx, "k", Query{
				ProjectID:      "p",
				RootID:         "r-refused",
				RootPath:       root,
				Scope:          Scope{HumanAudience: true, IncludeHidden: true},
				Extractor:      ext,
				WatchState:     func(context.Context) WatchProof { return proof },
				BackgroundWarm: true,
			})
		})
		waitWarmForTest(t, m, "k")
	}

	// First warm is refused admission: WaitWarm ends promptly, and WarmOnly still says a scan could help.
	runWarm()
	warmQ := Query{
		ProjectID:  "p",
		RootID:     "r-refused",
		RootPath:   root,
		Scope:      Scope{HumanAudience: true, IncludeHidden: true},
		Extractor:  ext,
		WatchState: func(context.Context) WatchProof { return proof },
		WarmOnly:   true,
	}
	res1, err := m.Enumerate(t.Context(), "k", warmQ)
	testutil.FailErr(t, "warm query after refusal", err)
	if !res1.Incomplete || !res1.ScanCouldHelp() {
		t.Fatalf("after refused warm = incomplete:%v scanCouldHelp:%v reasons:%v, want incomplete+ScanCouldHelp",
			res1.Incomplete, res1.ScanCouldHelp(), res1.IncompleteReasons)
	}

	// Once admission opens, the next search's warm populates declarations cleanly.
	refuse.Store(false)
	runWarm()
	res2, err := m.Enumerate(t.Context(), "k", warmQ)
	testutil.FailErr(t, "warm query after recovery", err)
	if res2.Incomplete || len(res2.Rows) != 1 || res2.Rows[0].Name != "RefusedSym" {
		t.Fatalf("after recovery = incomplete:%v rows:%v, want RefusedSym", res2.Incomplete, res2.Rows)
	}
}

func TestWarmInterruptedByConcurrentChangeEndsAndNextSearchRecovers(t *testing.T) {
	m := newTestManager(t)
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", m.Drain(context.Background())) })

	root := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a.go"), []byte("DECL function BeforeEdit\n"), 0o600))
	ext := &testVersionedExtractor{version: "v1"}

	var epoch atomic.Int64
	epoch.Store(1)
	var bumpOnce sync.Once
	m.beforeOpen = func(string) error {
		bumpOnce.Do(func() {
			epoch.Store(2)
			_ = os.WriteFile(filepath.Join(root, "a.go"), []byte("DECL function AfterEdit\n"), 0o600)
		})
		return nil
	}

	watchState := func(context.Context) WatchProof {
		return WatchProof{BootID: "boot-1", Epoch: uint64(epoch.Load()), Opened: 1, Valid: true}
	}
	runWarm := func() {
		m.Warm(t.Context(), "k", "p", "r-concurrent", root, ext, func(runCtx context.Context) {
			_, _ = m.Enumerate(runCtx, "k", Query{
				ProjectID:      "p",
				RootID:         "r-concurrent",
				RootPath:       root,
				Scope:          Scope{HumanAudience: true, IncludeHidden: true},
				Extractor:      ext,
				WatchState:     watchState,
				BackgroundWarm: true,
			})
		})
		waitWarmForTest(t, m, "k")
	}

	// First warm sees an epoch bump mid-scan: WaitWarm ends, coverage is withheld, and ScanCouldHelp stays true.
	runWarm()
	warmQ := Query{
		ProjectID:  "p",
		RootID:     "r-concurrent",
		RootPath:   root,
		Scope:      Scope{HumanAudience: true, IncludeHidden: true},
		Extractor:  ext,
		WatchState: watchState,
		WarmOnly:   true,
	}
	res1, err := m.Enumerate(t.Context(), "k", warmQ)
	testutil.FailErr(t, "warm query after concurrent change", err)
	if !res1.Incomplete || !res1.ScanCouldHelp() {
		t.Fatalf("after concurrent change = incomplete:%v scanCouldHelp:%v reasons:%v, want incomplete+ScanCouldHelp",
			res1.Incomplete, res1.ScanCouldHelp(), res1.IncompleteReasons)
	}

	// Next warm settles on the new epoch and publishes the updated declaration.
	runWarm()
	res2, err := m.Enumerate(t.Context(), "k", warmQ)
	testutil.FailErr(t, "warm query after second warm", err)
	if res2.Incomplete || len(res2.Rows) != 1 || res2.Rows[0].Name != "AfterEdit" {
		t.Fatalf("after second warm = incomplete:%v rows:%v, want AfterEdit", res2.Incomplete, res2.Rows)
	}
}

func TestWarmOnlyUncoveredWithCleanCatalogRunsZeroDiscoveries(t *testing.T) {
	m := newTestManager(t)
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", m.Drain(context.Background())) })

	root := t.TempDir()
	filePath := filepath.Join(root, "a.go")
	testutil.FailErr(t, "write file", os.WriteFile(filePath, []byte("DECL function CleanSym\n"), 0o600))

	const rootID = "r-warmonly-clean"
	ext := &testVersionedExtractor{version: "v1"}
	proof := WatchProof{BootID: "boot-1", Epoch: 1, Opened: 1, Valid: true}
	openClean := func(context.Context) (CleanIndex, bool) {
		return &stubCleanIndex{
			instance: 1,
			revision: 1,
			files:    []DiscoveredFile{{Path: "a.go"}},
		}, true
	}

	// Seed the store once so store.file exists on disk, then invalidate a.go so coverage no longer matches.
	_, err := m.Enumerate(t.Context(), "k", Query{
		ProjectID:      "p",
		RootID:         rootID,
		RootPath:       root,
		Scope:          Scope{HumanAudience: true, IncludeHidden: true},
		Extractor:      ext,
		WatchState:     func(context.Context) WatchProof { return proof },
		OpenCleanIndex: openClean,
	})
	testutil.FailErr(t, "initial enumerate", err)
	m.Invalidate(func(string) ([]string, bool) { return []string{"a.go"}, true })

	catalogDiscs := workcount.For("catalog_declaration_catalog_discoveries")
	before := catalogDiscs.Count(rootID)

	res, err := m.Enumerate(t.Context(), "k", Query{
		ProjectID:      "p",
		RootID:         rootID,
		RootPath:       root,
		Scope:          Scope{HumanAudience: true, IncludeHidden: true},
		Extractor:      ext,
		WatchState:     func(context.Context) WatchProof { return proof },
		OpenCleanIndex: openClean,
		WarmOnly:       true,
	})
	testutil.FailErr(t, "warm-only enumerate after invalidation", err)
	if !res.Incomplete || !res.ScanCouldHelp() {
		t.Fatalf("warm-only after invalidation = incomplete:%v scanCouldHelp:%v reasons:%v, want incomplete+ScanCouldHelp",
			res.Incomplete, res.ScanCouldHelp(), res.IncompleteReasons)
	}
	if got := catalogDiscs.Count(rootID) - before; got != 0 {
		t.Fatalf("warm-only uncovered with clean catalog ran %d discoveries, want 0", got)
	}
}

func TestReleaseRootCancelsAndWaitsForInFlightWarm(t *testing.T) {
	storeDir := t.TempDir()
	m := NewManager(Host{
		DirPath: func() (string, error) { return storeDir, nil },
	})
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", m.Drain(context.Background())) })

	root := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a.go"), []byte("DECL function LiveSym\n"), 0o600))
	ext := &testVersionedExtractor{version: "v1"}

	started := make(chan struct{})
	var warmExited atomic.Bool
	m.Warm(t.Context(), "k", "p", "r-release", root, ext, func(runCtx context.Context) {
		defer warmExited.Store(true)
		close(started)
		<-runCtx.Done()
	})
	testutil.AwaitClosed(t, "background warm started", started)

	testutil.FailErr(t, "ReleaseRoot", m.ReleaseRoot(t.Context(), root))
	if !warmExited.Load() {
		t.Fatal("ReleaseRoot returned while background warm goroutine was still running")
	}
	if err := os.RemoveAll(storeDir); err != nil {
		t.Fatalf("RemoveAll(storeDir) after ReleaseRoot failed: %v", err)
	}
}
