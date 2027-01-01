package declindex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/lycaon/lycaon/internal/workcount"
)

func TestWarmCoalescesWhileWorkerOwnsPublication(t *testing.T) {
	m := newTestManager(t)
	root := t.TempDir()
	store, err := m.StoreFor(t.Context(), Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: root})
	testutil.FailErr(t, "open warm store", err)
	ext := &testVersionedExtractor{version: "v1"}
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	m.Warm(t.Context(), Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: root}, ext, func(context.Context) {
		close(started)
		<-release
	})
	testutil.AwaitClosed(t, "warm worker admitted", started)
	store.mu.Lock()
	done := store.fill.done
	store.mu.Unlock()
	m.Warm(t.Context(), Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: root}, ext, func(context.Context) {
		t.Error("second worker ran during active warm")
	})
	store.mu.Lock()
	same := store.fill != nil && done != nil && store.fill.done == done
	store.mu.Unlock()
	if !same {
		t.Fatal("duplicate submission replaced the active worker")
	}
	unblock()
	testutil.AwaitClosed(t, "warm publication complete", done)
	store.mu.Lock()
	warming := store.fill != nil
	store.mu.Unlock()
	if warming {
		t.Fatal("worker completed without releasing the warm slot")
	}
}

func TestBackgroundWarmSkipsResultRows(t *testing.T) {
	m := newTestManager(t)
	root := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a.go"), []byte("DECL function WarmAlpha\nDECL function WarmBeta\n"), 0o600))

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
	if store.fill != nil {
		done = store.fill.done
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
		m.Warm(t.Context(), Tree{Key: "k", ProjectID: "p", RootID: "r-refused", RootPath: root}, ext, func(runCtx context.Context) {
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

	// Refused admission leaves coverage unproven and a scan useful.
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
		m.Warm(t.Context(), Tree{Key: "k", ProjectID: "p", RootID: "r-concurrent", RootPath: root}, ext, func(runCtx context.Context) {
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

	// An epoch change during the scan withholds coverage and leaves a scan useful.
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
	m.Invalidate(func(string) ([]string, bool) { return nil, true })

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
	m.Warm(t.Context(), Tree{Key: "k", ProjectID: "p", RootID: "r-release", RootPath: root}, ext, func(runCtx context.Context) {
		defer warmExited.Store(true)
		close(started)
		<-runCtx.Done()
	})
	testutil.AwaitClosed(t, "background warm started", started)

	testutil.FailErr(t, "RetireBinding", m.RetireBinding("", root, true, false, false))
	if !warmExited.Load() {
		t.Fatal("ReleaseRoot returned while background warm goroutine was still running")
	}
	if err := os.RemoveAll(storeDir); err != nil {
		t.Fatalf("RemoveAll(storeDir) after ReleaseRoot failed: %v", err)
	}
}

// A question that leaves between commits counts only its own files. The
// same worker finishes the next batch.
func TestQuestionLeavesSharedRead(t *testing.T) {
	m := newTestManager(t)
	root := t.TempDir()
	tree := Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: root}
	ext := factExtractor{"1"}
	q := Query{ProjectID: "p", RootID: "r", RootPath: root, Extractor: ext, BackgroundWarm: true}
	for _, path := range []string{"a.go", "b.go", "hidden.go"} {
		testutil.FailErr(t, "write "+path, os.WriteFile(filepath.Join(root, path), []byte(path), 0o600))
	}
	first, next := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(next) })
	defer resume()
	fill, started := m.Warm(t.Context(), tree, ext, func(ctx context.Context) {
		q.Admits = func(path string) bool { return path != "b.go" }
		one, err := m.Enumerate(ctx, tree.Key, q)
		if err != nil || one.FilesScanned != 2 {
			t.Errorf("first batch %v, %v", one, err)
		}
		close(first)
		<-next
		q.Admits = nil
		two, err := m.Enumerate(ctx, tree.Key, q)
		if err != nil || two.FilesScanned != 1 || two.FilesReused != 2 {
			t.Errorf("last batch %v, %v", two, err)
		}
	})
	if !started {
		t.Fatal("missing background read")
	}
	testutil.AwaitClosed(t, "first batch", first)
	joined, started := m.Warm(t.Context(), tree, ext, func(context.Context) { t.Error("second read") })
	if started || joined != fill {
		t.Fatal("lost first batch")
	}
	unread := filefacts.NewUnread(2, []string{"a.go", "b.go"})
	canceled, stop := context.WithCancel(t.Context())
	stop()
	expired, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()
	for _, ctx := range []context.Context{canceled, expired} {
		if read, err := joined.Wait(ctx, unread); read != 1 || !errors.Is(err, ctx.Err()) {
			t.Fatalf("left after %d of 2 files with %v, want 1 and %v", read, err, ctx.Err())
		}
	}
	resume()
	_, err := joined.Wait(t.Context(), unread)
	testutil.FailErr(t, "join", err)
	q.BackgroundWarm = false
	got, err := m.ReadFacts(t.Context(), tree.Key, q, FactQuery{WaitForFill: true}, func(s FactSnapshot) error {
		if len(s.Files) != 3 || s.Reader.Unread.Left() != 0 {
			t.Errorf("after shared read: %+v, missing %v", s.Files, s.Reader.Unread.Paths())
		}
		return nil
	})
	testutil.FailErr(t, "check facts", err)
	if got.FilesScanned != 0 || got.FilesReused != 3 {
		t.Fatalf("unchanged files: %+v", got)
	}
}

// A timed-out question leaves both the other question and the worker
// running. Only the last departure returns the worker to background width.
func TestFillTracksQuestionsWhileTheyWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fill := &Fill{done: make(chan struct{})}
		store := &Store{fill: fill}
		missing := filefacts.NewUnread(3, []string{"a", "b", "c"})
		first, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		second, cancel := context.WithCancel(t.Context())
		defer cancel()
		wait := func(ctx context.Context, want int, why error) {
			n, err := fill.Wait(ctx, missing)
			if n != want || !errors.Is(err, why) {
				t.Errorf("got %d, %v, want %d, %v", n, err, want, why)
			}
		}
		go wait(first, 1, context.DeadlineExceeded)
		go wait(second, 2, context.Canceled)
		synctest.Wait()
		store.recordFill([]string{"a", "other"})
		<-first.Done()
		synctest.Wait()
		if n := store.fillWorkers(); n != min(boundedWorkers(false), tsparse.MaxAnalysisFiles) {
			t.Errorf("one question left but the other gets %d readers", n)
		}
		store.recordFill([]string{"b"})
		cancel()
		synctest.Wait()
		if n := store.fillWorkers(); n != boundedWorkers(true) {
			t.Errorf("no questions left but still %d readers", n)
		}
		close(fill.done)
	})
}
