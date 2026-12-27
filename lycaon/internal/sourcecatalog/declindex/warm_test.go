package declindex

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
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
