package sessions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func buildEightDirNestedCheckoutFixture(t *testing.T, root string) {
	t.Helper()
	for _, name := range []string{"a", "b", "c"} {
		checkout := filepath.Join(root, "worktrees", name)
		testutil.FailErr(t, "mkdir checkout", os.MkdirAll(filepath.Join(checkout, "deep"), 0o700))
		testutil.FailErr(t, "write .git pointer", os.WriteFile(filepath.Join(checkout, ".git"), []byte("gitdir: ../main/.git\n"), 0o600))
		testutil.FailErr(t, "write checkout .env", os.WriteFile(filepath.Join(checkout, "deep", ".env"), []byte("TOKEN=checkout-"+name+"-initial-1111\n"), 0o600))
	}
	testutil.FailErr(t, "write status.md", os.WriteFile(filepath.Join(root, "status.md"), []byte("ready\n"), 0o600))
}

type credentialRootCounters struct {
	BaselinePasses      int64
	RepairPasses        int64
	ScopeSteps          int64
	EpochOnlySteps      int64
	TotalDirectories    int64
	TotalCandidateOpens int64
}

func rootCounters(files *credentialFiles, projectID, rootID string) credentialRootCounters {
	files.index.mu.Lock()
	defer files.index.mu.Unlock()
	root := files.index.roots[credentialRootKey(projectID, rootID)]
	if root == nil {
		return credentialRootCounters{}
	}
	return credentialRootCounters{
		BaselinePasses:      root.counts.baselinePasses,
		RepairPasses:        root.counts.repairPasses,
		ScopeSteps:          root.counts.scopeSteps,
		EpochOnlySteps:      root.counts.epochOnlySteps,
		TotalDirectories:    root.counts.totalDirectories.Load(),
		TotalCandidateOpens: root.counts.totalCandidateOpens.Load(),
	}
}

func TestCI03FiniteBatchReplayExactCounts(t *testing.T) {
	repochangetest.Acquire(t)

	setup := func(t *testing.T) (*credentialFiles, string, *credentialRoot, uint64) {
		t.Helper()
		files := credentialFilesFixture(t)
		rootDir := attachCredentialRoot(t, files)
		buildEightDirNestedCheckoutFixture(t, rootDir)
		const inc uint64 = 77
		files.index.coverage = func(string) repochange.CredentialWatchCoverage {
			return repochange.CredentialWatchCoverage{
				Watching:    true,
				Registered:  true,
				Complete:    true,
				Incarnation: inc,
			}
		}
		files.startCredentialIndex()
		t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
		// Admit without binding a competing real OS filesystem watcher so exact
		// synthetic visit/open counts are deterministic across platforms.
		rows, err := files.queries.ListProjectRoots(t.Context(), "proj-1")
		testutil.FailErr(t, "list fixture roots", err)
		r := files.index.reconcileRootsWithRegistrations(t.Context(), "proj-1", rows, nil)[0]
		_, err = files.index.await(t.Context(), r, nil, time.Time{}, nil)
		testutil.FailErr(t, "cold admit", err)
		return files, rootDir, r, inc
	}

	awaitReplay := func(t *testing.T, label string, files *credentialFiles, r *credentialRoot) {
		t.Helper()
		_, err := files.index.await(t.Context(), r, nil, time.Time{}, nil)
		testutil.FailErr(t, label, err)
	}

	t.Run("quiet", func(t *testing.T) {
		files, _, r, _ := setup(t)
		got := rootCounters(files, "proj-1", "r1")
		if got.BaselinePasses != 1 || got.RepairPasses != 0 || got.ScopeSteps != 0 || got.TotalDirectories != 8 || got.TotalCandidateOpens != 3 {
			t.Fatalf("quiet counters = %+v, want baseline=1 repair=0 scope=0 dirs=8 opens=3", got)
		}
		// Warm re-await adds zero walks or opens.
		awaitReplay(t, "warm await", files, r)
		got2 := rootCounters(files, "proj-1", "r1")
		if got2 != got {
			t.Fatalf("warm await changed counters: before=%+v after=%+v", got, got2)
		}
	})

	t.Run("irrelevant-leaf-content", func(t *testing.T) {
		files, rootDir, r, _ := setup(t)
		testutil.FailErr(t, "edit status.md", os.WriteFile(filepath.Join(rootDir, "status.md"), []byte("updated\n"), 0o600))
		repochange.Notify(t.Context(), repochange.Event{
			ProjectDir: rootDir,
			Kind:       repochange.WorktreeChanged,
			Source:     repochange.SourceWatcher,
			Changes:    []repochange.WorktreeChange{{Path: "status.md", Kind: repochange.WorktreeChangeContent}},
		})
		awaitReplay(t, "await irrelevant leaf", files, r)
		got := rootCounters(files, "proj-1", "r1")
		if got.BaselinePasses != 1 || got.RepairPasses != 0 || got.ScopeSteps != 0 || got.EpochOnlySteps != 1 || got.TotalDirectories != 8 || got.TotalCandidateOpens != 3 {
			t.Fatalf("leaf counters = %+v, want baseline=1 repair=0 scope=0 epochOnly=1 dirs=8 opens=3", got)
		}
	})

	t.Run("one-subtree-rotation", func(t *testing.T) {
		files, rootDir, r, _ := setup(t)
		envPath := filepath.Join(rootDir, "worktrees", "a", "deep", ".env")
		testutil.FailErr(t, "rotate a/.env", os.WriteFile(envPath, []byte("TOKEN=checkout-a-rotated-2222\n"), 0o600))
		repochange.Notify(t.Context(), repochange.Event{
			ProjectDir: rootDir,
			Kind:       repochange.WorktreeChanged,
			Source:     repochange.SourceWatcher,
			Changes:    []repochange.WorktreeChange{{Path: "worktrees/a", Kind: repochange.WorktreeChangeStructural}},
		})
		awaitReplay(t, "await subtree rotation", files, r)
		got := rootCounters(files, "proj-1", "r1")
		// 8 baseline + 2 ancestor spelling lookups (".", "worktrees") + 2 subtree dirs ("worktrees/a", "worktrees/a/deep").
		if got.BaselinePasses != 1 || got.RepairPasses != 0 || got.ScopeSteps != 1 || got.TotalDirectories != 12 || got.TotalCandidateOpens != 4 {
			t.Fatalf("one-subtree counters = %+v, want baseline=1 repair=0 scope=1 dirs=12 opens=4", got)
		}
		var sawRetired, sawActive bool
		for _, v := range files.harvest.FileValues("proj-1") {
			if v.Secret() == "checkout-a-initial-1111" && v.Retired {
				sawRetired = true
			}
			if v.Secret() == "checkout-a-rotated-2222" && !v.Retired {
				sawActive = true
			}
		}
		if !sawRetired || !sawActive {
			t.Fatalf("rotation did not retain retired + active bindings: %+v", files.harvest.FileValues("proj-1"))
		}
	})

	t.Run("covered-opening-suppressed", func(t *testing.T) {
		files, rootDir, r, inc := setup(t)
		files.index.mu.Lock()
		valEpoch := r.validatedEpoch
		files.index.mu.Unlock()
		repochange.Notify(t.Context(), repochange.Event{
			ProjectDir:    rootDir,
			Kind:          repochange.WorktreeChanged,
			Source:        repochange.SourceWatcher,
			ProducerCause: repochange.CauseOpeningBind,
			Changes:       []repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}},
			Opening:       repochange.OpeningProvenance{Incarnation: inc, Epoch: valEpoch},
			OpenedEpoch:   valEpoch.Value,
		})
		awaitReplay(t, "await covered opening", files, r)
		got := rootCounters(files, "proj-1", "r1")
		if got.BaselinePasses != 1 || got.RepairPasses != 0 || got.ScopeSteps != 0 || got.EpochOnlySteps != 1 || got.TotalDirectories != 8 || got.TotalCandidateOpens != 3 {
			t.Fatalf("covered opening counters = %+v, want baseline=1 repair=0 scope=0 epochOnly=1 dirs=8 opens=3", got)
		}
	})

	t.Run("gap-triggers-repair", func(t *testing.T) {
		files, rootDir, r, _ := setup(t)
		// Create an unexplained epoch gap before delivering an event.
		repochange.Advance(rootDir)
		ep := repochange.Advance(rootDir)
		files.index.changed(t.Context(), repochange.Event{
			ProjectDir:    rootDir,
			Kind:          repochange.WorktreeChanged,
			Source:        repochange.SourceWatcher,
			Changes:       []repochange.WorktreeChange{{Path: "status.md", Kind: repochange.WorktreeChangeContent}},
			EpochBootID:   ep.BootID,
			WorktreeEpoch: ep.Value,
		})
		awaitReplay(t, "await gap repair", files, r)
		got := rootCounters(files, "proj-1", "r1")
		if got.BaselinePasses != 1 || got.RepairPasses != 1 || got.TotalDirectories != 16 {
			t.Fatalf("gap counters = %+v, want baseline=1 repair=1 dirs=16", got)
		}
	})

	t.Run("burst-deduplicates-overlapping-scopes-and-preserves-post-cut", func(t *testing.T) {
		files, rootDir, r, _ := setup(t)
		runCI03FiniteBatchBurstOverlap(t, files, rootDir, r, awaitReplay)
	})

	t.Run("burst-with-resync-folds-into-single-full-cut", func(t *testing.T) {
		files, rootDir, r, _ := setup(t)
		runCI03FiniteBatchResyncFold(t, files, rootDir, r, awaitReplay)
	})
}

func runCI03FiniteBatchBurstOverlap(
	t *testing.T,
	files *credentialFiles,
	rootDir string,
	r *credentialRoot,
	awaitReplay func(*testing.T, string, *credentialFiles, *credentialRoot),
) {
	t.Helper()
	var evs []repochange.Event
	for _, ch := range []repochange.WorktreeChange{
		{Path: "worktrees", Kind: repochange.WorktreeChangeStructural},
		{Path: "worktrees", Kind: repochange.WorktreeChangeStructural},
		{Path: "worktrees/a", Kind: repochange.WorktreeChangeStructural},
		{Path: "status.md", Kind: repochange.WorktreeChangeContent},
	} {
		ep := repochange.Advance(rootDir)
		evs = append(evs, repochange.Event{
			ProjectDir:    rootDir,
			Kind:          repochange.WorktreeChanged,
			Source:        repochange.SourceWatcher,
			Changes:       []repochange.WorktreeChange{ch},
			EpochBootID:   ep.BootID,
			WorktreeEpoch: ep.Value,
		})
	}
	files.index.mu.Lock()
	now := files.index.now()
	for _, ev := range evs {
		r.pending.enqueue(ev, now)
	}
	files.index.schedule(t.Context(), r)
	files.index.mu.Unlock()

	awaitReplay(t, "await deduped burst", files, r)
	got := rootCounters(files, "proj-1", "r1")
	if got.BaselinePasses != 1 || got.RepairPasses != 0 || got.ScopeSteps != 1 || got.TotalDirectories != 16 {
		t.Fatalf("burst dedup counters = %+v, want baseline=1 repair=0 scope=1 dirs=16 (8+1+7)", got)
	}
	testutil.FailErr(t, "post-cut rotation", os.WriteFile(filepath.Join(rootDir, "worktrees", "b", "deep", ".env"), []byte("TOKEN=post-cut-3333\n"), 0o600))
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: "worktrees/b/deep/.env", Kind: repochange.WorktreeChangeContent}},
	})
	awaitReplay(t, "await post-cut edit", files, r)
	found := false
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "post-cut-3333" && !v.Retired {
			found = true
		}
	}
	if !found {
		t.Fatal("post-cut rotation was lost")
	}
	var midWorktreesScans, midPostCutScans atomic.Int32
	var midTargetMu sync.Mutex
	var midTarget string
	atMidHold, releaseMidHoldCh := make(chan struct{}), make(chan struct{})
	releaseMidHold := sync.OnceFunc(func() { close(releaseMidHoldCh) })
	t.Cleanup(releaseMidHold)
	var midHoldOnce sync.Once
	files.index.onScan = func(_, rel string) {
		if rel == "worktrees" {
			midWorktreesScans.Add(1)
		}
		midTargetMu.Lock()
		target := midTarget
		midTargetMu.Unlock()
		if target != "" && rel == target {
			midPostCutScans.Add(1)
		}
	}
	files.index.onAnchoredHook = func(stage, rel string) {
		if stage == "after_observe" && midWorktreesScans.Load() > 0 && strings.HasPrefix(rel, "worktrees/") {
			midHoldOnce.Do(func() {
				midTargetMu.Lock()
				midTarget = rel
				midTargetMu.Unlock()
				close(atMidHold)
				<-releaseMidHoldCh
			})
		}
	}
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: "worktrees", Kind: repochange.WorktreeChangeStructural}},
	})
	testutil.AwaitClosed(t, "deterministic mid-batch candidate observed", atMidHold)
	midTargetMu.Lock()
	chosenMid := midTarget
	midTargetMu.Unlock()
	testutil.FailErr(t, "mid-batch rotate", os.WriteFile(filepath.Join(rootDir, filepath.FromSlash(chosenMid)), []byte("TOKEN=deterministic-mid-cut-4444\n"), 0o600))
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: chosenMid, Kind: repochange.WorktreeChangeContent}},
	})
	releaseMidHold()
	awaitReplay(t, "await deterministic mid-batch rotation", files, r)
	if midWorktreesScans.Load() != 1 || midPostCutScans.Load() != 1 {
		t.Fatalf("deterministic mid-batch counts: worktrees=%d postCut(%q)=%d, want 1/1", midWorktreesScans.Load(), chosenMid, midPostCutScans.Load())
	}
}

func runCI03FiniteBatchResyncFold(
	t *testing.T,
	files *credentialFiles,
	rootDir string,
	r *credentialRoot,
	awaitReplay func(*testing.T, string, *credentialFiles, *credentialRoot),
) {
	t.Helper()
	var evs []repochange.Event
	for _, ch := range []repochange.WorktreeChange{
		{Path: "worktrees", Kind: repochange.WorktreeChangeStructural},
		{Path: "worktrees", Kind: repochange.WorktreeChangeStructural},
		{Path: "worktrees/a", Kind: repochange.WorktreeChangeStructural},
		{Path: "status.md", Kind: repochange.WorktreeChangeContent},
		{Path: ".", Kind: repochange.WorktreeChangeResync},
	} {
		ep := repochange.Advance(rootDir)
		evs = append(evs, repochange.Event{
			ProjectDir:    rootDir,
			Kind:          repochange.WorktreeChanged,
			Source:        repochange.SourceWatcher,
			Changes:       []repochange.WorktreeChange{ch},
			EpochBootID:   ep.BootID,
			WorktreeEpoch: ep.Value,
		})
	}
	files.index.mu.Lock()
	now := files.index.now()
	for _, ev := range evs {
		r.pending.enqueue(ev, now)
	}
	files.index.schedule(t.Context(), r)
	files.index.mu.Unlock()

	awaitReplay(t, "await folded resync burst", files, r)
	got := rootCounters(files, "proj-1", "r1")
	if got.BaselinePasses != 1 || got.RepairPasses != 1 || got.ScopeSteps != 0 || got.TotalDirectories != 16 {
		t.Fatalf("folded resync burst counters = %+v, want baseline=1 repair=1 scope=0 dirs=16 (8+8)", got)
	}
}

func TestCI03UnrelatedContentEventsAcrossColdToolAndWarmAdmission(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	buildEightDirNestedCheckoutFixture(t, rootDir)
	files.index.register = noNativeCredentialRegistration
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 11}
	}
	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	// Emit unrelated content-only events deterministically before cold admission,
	// during the baseline scan, and before tool admission (zero real-time tickers).
	var writerEvents atomic.Int64
	emitUnrelated := func() {
		repochange.Notify(context.Background(), repochange.Event{
			ProjectDir: rootDir,
			Kind:       repochange.WorktreeChanged,
			Source:     repochange.SourceWatcher,
			Changes:    []repochange.WorktreeChange{{Path: "status.md", Kind: repochange.WorktreeChangeContent}},
		})
		writerEvents.Add(1)
	}
	files.index.onScan = func(_, rel string) {
		if rel == "." {
			emitUnrelated()
		}
	}
	emitUnrelated()

	// Cold admission with active unrelated churn.
	secRT := &security.Runtime{CredentialFiles: files}
	_, err := secRT.ModelScreeningValuesForWait(t.Context(), tools.CredentialWait{ProjectID: "proj-1", SessionID: "coord"})
	testutil.FailErr(t, "cold model admission under churn", err)

	// Tool admission with another unrelated event arriving right before invocation.
	emitUnrelated()
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register cmd probe", registry.Register("wait", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "ok", nil
	}))
	executor := toolexecution.NewExecutor(nil, registry, "implement")
	out, err := executor.Invoke(t.Context(), "wait", map[string]any{}, tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "coord", ToolCallID: "c1", Agent: "implement"},
		Effects:  tools.InvocationEffects{CredentialFiles: files},
	})
	testutil.FailErr(t, "tool admission under churn", err)
	if out != "ok" {
		t.Fatalf("tool output = %q, want ok", out)
	}

	if got := writerEvents.Load(); got < 3 {
		t.Fatalf("unrelated writer events = %d, want >= 3", got)
	}

	// Warm re-await after writer stops.
	testutil.FailErr(t, "warm await", awaitCredentials(t.Context(), files))
	got := rootCounters(files, "proj-1", "r1")
	if got.BaselinePasses != 1 || got.RepairPasses != 0 || got.ScopeSteps != 0 || got.TotalDirectories != 8 {
		t.Fatalf("unrelated writer triggered extra walks: %+v", got)
	}
}

func TestCI03PendingBoundsAndUnrelatedRootResponsiveness(t *testing.T) {
	// 1. O(N log N) deduplicateScopes with 65,536 unrelated siblings must stay fast
	// and preserve distinct spellings without string-prefix false subsumption.
	const n = maxPendingBatchPaths
	paths := make([]string, 0, n+4)
	for idx := range n {
		paths = append(paths, fmt.Sprintf("dir/file-%05d.txt", idx))
	}
	paths = append(paths, "foo", "foo.env", "foo/bar", "A/.env", "a/.env")
	deduped := deduplicateScopes(paths)
	if !slices.Contains(deduped, "foo") || !slices.Contains(deduped, "foo.env") || slices.Contains(deduped, "foo/bar") {
		t.Fatalf("segment subsumption violated for foo/foo.env/foo/bar")
	}
	if !slices.Contains(deduped, "A/.env") || !slices.Contains(deduped, "a/.env") {
		t.Fatalf("distinct case spellings A/.env and a/.env were collapsed")
	}

	// 2. Repeated overlapping bursts exceeding total path occurrence cap collapse
	// into a single bounded overflow marker while an unrelated root stays responsive.
	var stream credentialPendingStream
	repeated := make([]repochange.WorktreeChange, 1024)
	for idx := range repeated {
		repeated[idx] = repochange.WorktreeChange{Path: fmt.Sprintf("sub/f-%d.txt", idx), Kind: repochange.WorktreeChangeStructural}
	}
	now := time.Now()
	for gen := uint64(2); gen <= 80; gen++ {
		stream.enqueue(repochange.Event{
			Kind:          repochange.WorktreeChanged,
			Changes:       repeated,
			EpochBootID:   "boot-1",
			WorktreeEpoch: gen,
		}, now)
	}
	if !stream.overflowed || len(stream.events) != 0 || stream.totalPaths != 0 || stream.overflowEpoch.Value != 80 {
		t.Fatalf("pending stream did not collapse repeated path occurrences: overflowed=%v events=%d totalPaths=%d high=%+v",
			stream.overflowed, len(stream.events), stream.totalPaths, stream.overflowEpoch)
	}
}

func TestCI03OversizeIdentityReplacementAndSafeErrors(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	files.index.register = noNativeCredentialRegistration
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 5}
	}
	secretRel := filepath.Join("nested-secret-dir", ".env")
	secretAbs := filepath.Join(rootDir, secretRel)
	testutil.FailErr(t, "mkdir nested", os.MkdirAll(filepath.Dir(secretAbs), 0o700))

	writeOversized := func(path string) {
		f, err := os.Create(path)
		testutil.FailErr(t, "create oversized", err)
		testutil.FailErr(t, "truncate oversized", f.Truncate(credentialFileBytes+1))
		testutil.FailErr(t, "close oversized", f.Close())
	}
	writeOversized(secretAbs)

	var scans atomic.Int32
	files.index.onScan = func(string, string) { scans.Add(1) }

	// 10 concurrent waiters all see one failed pass and sanitized errors.
	secRT := &security.Runtime{CredentialFiles: files}
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for idx := range 10 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, err := secRT.ModelScreeningValuesForWait(t.Context(), tools.CredentialWait{ProjectID: "proj-1", SessionID: fmt.Sprintf("s-%d", id)})
			errs <- err
		}(idx)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		var issue *projectroot.CoverageIssue
		if !errors.As(err, &issue) || issue.Reason != projectroot.CoverageReasonOversizedFile {
			t.Fatalf("oversize waiter error = %v, want CoverageIssue(oversized_file)", err)
		}
		if strings.Contains(err.Error(), "nested-secret-dir") || strings.Contains(err.Error(), ".env") {
			t.Fatalf("oversize error leaked candidate path: %q", err.Error())
		}
	}
	if got := scans.Load(); got != 1 {
		t.Fatalf("concurrent oversize waiters triggered %d scans, want 1", got)
	}

	// Tool admission also gets sanitized ToolReject without triggering another scan.
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register tool", registry.Register("wait", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "unexpected", nil
	}))
	executor := toolexecution.NewExecutor(nil, registry, "implement")
	_, toolErr := executor.Invoke(t.Context(), "wait", map[string]any{}, tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "s-tool", ToolCallID: "tc1", Agent: "implement"},
		Effects:  tools.InvocationEffects{CredentialFiles: files},
	})
	reject := toolrejection.AsToolReject(toolErr)
	if reject == nil || reject.Code != toolrejection.OutboundSecretScreenFailedCode || reject.Retryable {
		t.Fatalf("tool reject = %+v (err=%v), want non-retryable OutboundSecretScreenFailedCode", reject, toolErr)
	}
	if reason, _ := reject.Data["reason"].(string); strings.Contains(reason, "nested-secret-dir") || strings.Contains(reason, ".env") {
		t.Fatalf("tool rejection leaked candidate path: %q", reason)
	}
	if got := scans.Load(); got != 1 {
		t.Fatalf("unchanged tool caller triggered %d scans, want 1", got)
	}

	// Replace with a DIFFERENT oversized file (different inode) without notification.
	replacement := secretAbs + ".tmp"
	writeOversized(replacement)
	testutil.FailErr(t, "atomic replace oversized", os.Rename(replacement, secretAbs))

	// First caller detects changed identity and runs ONE shared failed revalidation.
	if err := awaitCredentials(t.Context(), files); !errors.Is(err, projectroot.ErrCoverageOversized) {
		t.Fatalf("replacement oversized await = %v, want ErrCoverageOversized", err)
	}
	if got := scans.Load(); got != 2 {
		t.Fatalf("replaced oversized file triggered %d scans, want 2", got)
	}
	// Subsequent unchanged callers trigger ZERO additional scans.
	for range 3 {
		if err := awaitCredentials(t.Context(), files); !errors.Is(err, projectroot.ErrCoverageOversized) {
			t.Fatalf("repeat after replacement = %v, want ErrCoverageOversized", err)
		}
	}
	if got := scans.Load(); got != 2 {
		t.Fatalf("unchanged callers after replacement triggered %d scans, want 2", got)
	}

	// Shrink without notification → ONE shared full recovery succeeds.
	testutil.FailErr(t, "shrink file", os.WriteFile(secretAbs, []byte("API_KEY=recovered-9999\n"), 0o600))
	testutil.FailErr(t, "recover after shrink", awaitCredentials(t.Context(), files))
	if got := scans.Load(); got != 3 {
		t.Fatalf("recovery after shrink triggered %d scans, want 3", got)
	}
}

type failingFileValueStore struct {
	mu      sync.Mutex
	values  map[string]string
	failSet atomic.Bool
	sets    atomic.Int32
}

func (s *failingFileValueStore) IDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.values))
	for k := range s.values {
		out = append(out, k)
	}
	return out
}

func (s *failingFileValueStore) Get(id string) (credentialstore.SecretValue, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.values[id]
	if !ok {
		return "", false
	}
	return credentialstore.SecretValue(v), true
}

func (s *failingFileValueStore) Set(id, value string) error {
	s.sets.Add(1)
	if s.failSet.Load() {
		return errors.New("simulated vault write error /private/secret/path")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values == nil {
		s.values = map[string]string{}
	}
	s.values[id] = value
	return nil
}

func (s *failingFileValueStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, id)
	return nil
}

func TestCI03TransientStorageBudgetAndFailedDeletionRetry(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	store := &failingFileValueStore{values: map[string]string{}}
	testutil.FailErr(t, "attach failing store", files.harvest.RestoreFiles(store))

	rootDir := attachCredentialRoot(t, files)
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	files.index.register = noNativeCredentialRegistration
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 9}
	}
	files.index.transientBackoff = time.Millisecond

	envPath := filepath.Join(rootDir, ".env")
	testutil.FailErr(t, "seed .env", os.WriteFile(envPath, []byte("TOKEN=persist-initial-1111\n"), 0o600))

	// Persistent storage failure: initial pass + at most 2 automatic repairs = 3 scans total.
	store.failSet.Store(true)
	var scans atomic.Int32
	files.index.onScan = func(string, string) { scans.Add(1) }

	err := awaitCredentials(t.Context(), files)
	var issue *projectroot.CoverageIssue
	if !errors.As(err, &issue) || !issue.Retryable || issue.Reason != projectroot.CoverageReasonStorageFailed {
		t.Fatalf("storage failure error = %v, want retryable CoverageIssue(storage_failed)", err)
	}
	if strings.Contains(err.Error(), "/private/secret/path") {
		t.Fatalf("storage failure leaked raw error: %q", err.Error())
	}
	if got := scans.Load(); got != 3 {
		t.Fatalf("persistent storage failure scans = %d, want 3 (1 initial + 2 repairs)", got)
	}

	// Normal repeat callers never reset the budget.
	for range 3 {
		if repeatErr := awaitCredentials(t.Context(), files); !errors.Is(repeatErr, projectroot.ErrCoverageStorage) {
			t.Fatalf("repeat after exhausted storage failure = %v", repeatErr)
		}
	}
	if got := scans.Load(); got != 3 {
		t.Fatalf("repeat callers reset transient budget: scans = %d, want 3", got)
	}

	// Restore storage and deliberately retry.
	store.failSet.Store(false)
	files.RetryCoverage("proj-1")
	testutil.FailErr(t, "recover after deliberate retry", awaitCredentials(t.Context(), files))

	// Now delete .env alongside a new .env.next so the vault commit must persist
	// a changed payload, and fail the vault commit: root.known MUST retain .env
	// so the failed deletion does not disappear from the next full reconciliation.
	files.startCredentialIndex()
	testutil.FailErr(t, "remove .env", os.Remove(envPath))
	testutil.FailErr(t, "add .env.next", os.WriteFile(filepath.Join(rootDir, ".env.next"), []byte("NEXT=vault-write-trigger-2222\n"), 0o600))
	store.failSet.Store(true)
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes: []repochange.WorktreeChange{
			{Path: ".env", Kind: repochange.WorktreeChangeStructural},
			{Path: ".env.next", Kind: repochange.WorktreeChangeStructural},
		},
	})
	if delErr := awaitCredentials(t.Context(), files); !errors.Is(delErr, projectroot.ErrCoverageStorage) {
		t.Fatalf("failed deletion await = %v, want ErrCoverageStorage", delErr)
	}
	files.index.mu.Lock()
	r := files.index.roots[credentialRootKey("proj-1", "r1")]
	stillKnown := r.known[".env"]
	files.index.mu.Unlock()
	if !stillKnown {
		t.Fatal("failed deletion disappeared from root.known before vault commit succeeded")
	}

	// Restore storage and retry: the still-absent .env must be retired now!
	store.failSet.Store(false)
	files.RetryCoverage("proj-1")
	testutil.FailErr(t, "retry failed deletion", awaitCredentials(t.Context(), files))
	var sawInitialRetired, sawNextActive bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "persist-initial-1111" && v.Retired {
			sawInitialRetired = true
		}
		if v.Secret() == "vault-write-trigger-2222" && !v.Retired {
			sawNextActive = true
		}
	}
	if !sawInitialRetired || !sawNextActive {
		t.Fatalf("retry after failed deletion did not retire .env and commit .env.next: %+v", files.harvest.FileValues("proj-1"))
	}
}

func TestCI03MultiRootRecheckAndRootReplacement(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	rootA := attachCredentialRoot(t, files)
	rootB := t.TempDir()
	testutil.FailErr(t, "attach root B", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r2", ProjectID: "proj-1", Path: rootB, Label: "root-b", IsPrimary: 0, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
	}))
	testutil.FailErr(t, "seed root A .env", os.WriteFile(filepath.Join(rootA, ".env"), []byte("TOKEN=root-a-v1-1111\n"), 0o600))
	testutil.FailErr(t, "seed root B .env", os.WriteFile(filepath.Join(rootB, ".env"), []byte("TOKEN=root-b-v1-2222\n"), 0o600))

	files.index.register = noNativeCredentialRegistration
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 3}
	}
	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	// While root B is scanning, rotate root A! Await must recheck all roots and
	// observe root A's rotation before returning.
	var rotatedOnce sync.Once
	files.index.onScan = func(rootPath, _ string) {
		if filepath.Clean(rootPath) == filepath.Clean(rootB) {
			rotatedOnce.Do(func() {
				_ = os.WriteFile(filepath.Join(rootA, ".env"), []byte("TOKEN=root-a-v2-3333\n"), 0o600)
				repochange.Notify(context.Background(), repochange.Event{
					ProjectDir: rootA,
					Kind:       repochange.WorktreeChanged,
					Source:     repochange.SourceWatcher,
					Changes:    []repochange.WorktreeChange{{Path: ".env", Kind: repochange.WorktreeChangeContent}},
				})
			})
		}
	}
	testutil.FailErr(t, "await both roots", awaitCredentials(t.Context(), files))
	foundV2 := false
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "root-a-v2-3333" && !v.Retired {
			foundV2 = true
		}
	}
	if !foundV2 {
		t.Fatal("Await did not recheck root A after waiting on root B")
	}
}

func TestCI03AnchoredSymlinksPrivateDirsAndCaseSemantics(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	files.index.register = noNativeCredentialRegistration
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 21}
	}
	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	// Create a .git directory with a file named .env inside it (must be rejected even on targeted delta).
	gitDir := filepath.Join(rootDir, ".git")
	testutil.FailErr(t, "mkdir .git", os.MkdirAll(gitDir, 0o700))
	testutil.FailErr(t, "write .git/.env", os.WriteFile(filepath.Join(gitDir, ".env"), []byte("TOKEN=git-internal-9999\n"), 0o600))

	// Create an outside directory with a credential and symlink to it.
	outsideDir := t.TempDir()
	testutil.FailErr(t, "write outside .env", os.WriteFile(filepath.Join(outsideDir, ".env"), []byte("TOKEN=outside-escape-8888\n"), 0o600))
	testutil.FailErr(t, "symlink dir", os.Symlink(outsideDir, filepath.Join(rootDir, "linked")))

	// Create a normal subdirectory with .env.
	subDir := filepath.Join(rootDir, "sub")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(subDir, 0o700))
	testutil.FailErr(t, "write sub/.env", os.WriteFile(filepath.Join(subDir, ".env"), []byte("TOKEN=sub-initial-1111\n"), 0o600))

	testutil.FailErr(t, "initial admit", awaitCredentials(t.Context(), files))
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "git-internal-9999" || v.Secret() == "outside-escape-8888" {
			t.Fatalf("indexed forbidden .git or symlinked outside credential: %+v", v)
		}
	}

	// Targeted delta directly naming .git/.env and linked/.env must NOT read them.
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes: []repochange.WorktreeChange{
			{Path: ".git/.env", Kind: repochange.WorktreeChangeStructural},
			{Path: "linked/.env", Kind: repochange.WorktreeChangeStructural},
		},
	})
	testutil.FailErr(t, "await forbidden targeted deltas", awaitCredentials(t.Context(), files))
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "git-internal-9999" || v.Secret() == "outside-escape-8888" {
			t.Fatalf("targeted delta read forbidden .git or symlinked outside credential: %+v", v)
		}
	}

	// Verify case-only rename retirement (on case-insensitive FS) or distinct sibling preservation (on case-sensitive FS).
	testutil.FailErr(t, "rename sub/.env to sub/.ENV", os.Rename(filepath.Join(subDir, ".env"), filepath.Join(subDir, ".ENV")))
	testutil.FailErr(t, "update sub/.ENV", os.WriteFile(filepath.Join(subDir, ".ENV"), []byte("TOKEN=sub-upper-2222\n"), 0o600))
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: "sub/.ENV", Kind: repochange.WorktreeChangeStructural}},
	})
	testutil.FailErr(t, "await case rename", awaitCredentials(t.Context(), files))

	var sawOldRetired, sawNewActive bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "sub-initial-1111" && v.Retired {
			sawOldRetired = true
		}
		if v.Secret() == "sub-upper-2222" && !v.Retired {
			sawNewActive = true
		}
	}
	if !sawOldRetired || !sawNewActive {
		t.Fatalf("case rename did not retire old binding and activate new binding: %+v", files.harvest.FileValues("proj-1"))
	}
	files.index.mu.Lock()
	r := files.index.roots[credentialRootKey("proj-1", "r1")]
	hasLower := r.known["sub/.env"]
	hasUpper := r.known["sub/.ENV"]
	files.index.mu.Unlock()
	if hasLower || !hasUpper {
		t.Fatalf("known after case rename: sub/.env=%v sub/.ENV=%v, want false/true", hasLower, hasUpper)
	}
}

func TestCI03DeterministicSubstitutionAndStreamingCancellation(t *testing.T) {
	repochangetest.Acquire(t)

	t.Run("swap-before-open-invalidates-and-repairs-without-counting-unproven-open", func(t *testing.T) {
		files := credentialFilesFixture(t)
		rootDir := attachCredentialRoot(t, files)
		t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
		files.index.register = func(context.Context, string) func() { return func() {} }
		files.index.coverage = func(string) repochange.CredentialWatchCoverage {
			return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 31}
		}
		files.index.transientBackoff = time.Millisecond
		envPath := filepath.Join(rootDir, ".env")
		testutil.FailErr(t, "write initial .env", os.WriteFile(envPath, []byte("TOKEN=before-swap-1111\n"), 0o600))

		// Deterministically replace .env with a new inode between Lstat and Open
		// on the first attempt so readAnchoredFile detects the identity mismatch
		// and repairs cleanly on the automatic retry.
		var swapped atomic.Bool
		var swapErrMu sync.Mutex
		var swapWriteErr, swapRenameErr error
		files.index.onAnchoredHook = func(stage, rel string) {
			if stage == "before_open" && rel == ".env" && swapped.CompareAndSwap(false, true) {
				tmp := envPath + ".swap"
				wErr := os.WriteFile(tmp, []byte("TOKEN=after-swap-2222\n"), 0o600)
				var rErr error
				if wErr == nil {
					rErr = os.Rename(tmp, envPath)
				}
				swapErrMu.Lock()
				swapWriteErr, swapRenameErr = wErr, rErr
				swapErrMu.Unlock()
			}
		}

		testutil.FailErr(t, "await after deterministic open swap", awaitCredentials(t.Context(), files))
		if !swapped.Load() {
			t.Fatal("deterministic before_open hook did not fire")
		}
		swapErrMu.Lock()
		gotWriteErr, gotRenameErr := swapWriteErr, swapRenameErr
		swapErrMu.Unlock()
		testutil.FailErr(t, "write swap temp file in before_open hook", gotWriteErr)
		testutil.FailErr(t, "rename swap file in before_open hook", gotRenameErr)
		got := rootCounters(files, "proj-1", "r1")
		if got.TotalCandidateOpens != 1 {
			t.Fatalf("totalCandidateOpens = %d, want 1 (unproven swapped open must not be counted)", got.TotalCandidateOpens)
		}
		var sawAfter bool
		for _, v := range files.harvest.FileValues("proj-1") {
			if v.Secret() == "after-swap-2222" && !v.Retired {
				sawAfter = true
			}
		}
		if !sawAfter {
			t.Fatalf("repaired pass did not harvest post-swap value: %+v", files.harvest.FileValues("proj-1"))
		}
	})

	t.Run("swap-dir-before-seed-blocks-uncertain-admission", func(t *testing.T) {
		files := credentialFilesFixture(t)
		rootDir := attachCredentialRoot(t, files)
		t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
		files.index.register = func(context.Context, string) func() { return func() {} }
		files.index.coverage = func(string) repochange.CredentialWatchCoverage {
			return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 32}
		}
		files.index.transientBackoff = time.Millisecond
		subDir := filepath.Join(rootDir, "swapdir")
		outsideDir := t.TempDir()
		testutil.FailErr(t, "mkdir swapdir", os.MkdirAll(subDir, 0o700))
		testutil.FailErr(t, "write outside .env", os.WriteFile(filepath.Join(outsideDir, ".env"), []byte("TOKEN=outside-swapped-9999\n"), 0o600))

		// Replace swapdir with a symlink to outsideDir right before watch seeding.
		var swapped atomic.Bool
		var swapErrMu sync.Mutex
		var swapRemoveErr, swapSymlinkErr error
		files.index.onAnchoredHook = func(stage, rel string) {
			if stage == "before_seed" && rel == "swapdir" && swapped.CompareAndSwap(false, true) {
				rmErr := os.RemoveAll(subDir)
				var lnErr error
				if rmErr == nil {
					lnErr = os.Symlink(outsideDir, subDir)
				}
				swapErrMu.Lock()
				swapRemoveErr, swapSymlinkErr = rmErr, lnErr
				swapErrMu.Unlock()
			}
		}

		// Automatic repair pass re-walks root, sees swapdir is now a symlink,
		// skips it safely without reading outsideDir/.env, and settles cleanly.
		testutil.FailErr(t, "await after dir-to-symlink swap", awaitCredentials(t.Context(), files))
		if !swapped.Load() {
			t.Fatal("before_seed hook did not fire")
		}
		swapErrMu.Lock()
		gotRemoveErr, gotSymlinkErr := swapRemoveErr, swapSymlinkErr
		swapErrMu.Unlock()
		testutil.FailErr(t, "remove swapdir in before_seed hook", gotRemoveErr)
		testutil.FailErr(t, "create outside symlink in before_seed hook", gotSymlinkErr)
		gotTarget, readlinkErr := os.Readlink(subDir)
		testutil.FailErr(t, "readlink swapdir after before_seed swap", readlinkErr)
		if gotTarget != outsideDir {
			t.Fatalf("swapdir symlink target = %q, want %q", gotTarget, outsideDir)
		}
		for _, v := range files.harvest.FileValues("proj-1") {
			if v.Secret() == "outside-swapped-9999" {
				t.Fatalf("swapped directory leaked outside credential: %+v", v)
			}
		}
	})

	t.Run("large-directory-streaming-and-cancellation", runCI03WideDirStreamingSubtest)
	t.Run("failed-alias-lookup-blocks-readiness-then-recovers", runCI03FailedAliasLookupSubtest)
}

func runCI03WideDirStreamingSubtest(t *testing.T) {
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	files.index.register = noNativeCredentialRegistration
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 33}
	}
	bigDir := filepath.Join(rootDir, "big")
	testutil.FailErr(t, "mkdir big", os.MkdirAll(bigDir, 0o700))
	for idx := range 600 {
		testutil.FailErr(t, "write ordinary", os.WriteFile(filepath.Join(bigDir, fmt.Sprintf("f-%03d.txt", idx)), []byte("x"), 0o600))
	}

	var workMu sync.Mutex
	var cumulative []uint64
	var jobIDs []string
	files.index.onWorkUnit = func(projectID, rootID, joinedJobID string, total uint64) {
		if projectID == "proj-1" && rootID == "r1" {
			workMu.Lock()
			cumulative = append(cumulative, total)
			jobIDs = append(jobIDs, joinedJobID)
			workMu.Unlock()
		}
	}

	atBigBeforeList, releaseBig := make(chan struct{}), make(chan struct{})
	var bigOnce sync.Once
	files.index.onAnchoredHook = func(stage, rel string) {
		if stage == "before_list" && rel == "big" {
			bigOnce.Do(func() {
				close(atBigBeforeList)
				<-releaseBig
			})
		}
	}
	awaitDone := make(chan error, 1)
	go func() { awaitDone <- awaitCredentials(t.Context(), files) }()
	testutil.AwaitClosed(t, "reached big before_list", atBigBeforeList)
	workMu.Lock()
	beforeListCount := len(cumulative)
	workMu.Unlock()
	close(releaseBig)
	testutil.FailErr(t, "stream wide directory", testutil.Receive(t, "wide dir await", awaitDone))

	workMu.Lock()
	gotCum := slices.Clone(cumulative)
	gotIDs := slices.Clone(jobIDs)
	workMu.Unlock()
	if len(gotCum) < beforeListCount+3 {
		t.Fatalf("expected >=3 chunk progress callbacks for 600-file dir, got before=%d total=%d (%v)", beforeListCount, len(gotCum), gotCum)
	}
	for idx := 1; idx < len(gotCum); idx++ {
		if gotCum[idx] <= gotCum[idx-1] {
			t.Fatalf("cumulative work units did not strictly increase: %v", gotCum)
		}
		if gotIDs[idx] != gotIDs[0] || gotIDs[0] == "" {
			t.Fatalf("inconsistent joinedJobID within one job: %v", gotIDs)
		}
	}
	if gotCum[len(gotCum)-1] < 601 {
		t.Fatalf("final cumulative work units = %d, want >= 601", gotCum[len(gotCum)-1])
	}
	firstJobID := gotIDs[0]

	files.index.onAnchoredHook = nil
	movedAside := rootDir + "-old-stream"
	testutil.FailErr(t, "rename root aside", os.Rename(rootDir, movedAside))
	t.Cleanup(func() { _ = os.RemoveAll(movedAside) })
	testutil.FailErr(t, "recreate root", os.Mkdir(rootDir, 0o700))
	testutil.FailErr(t, "seed new root file", os.WriteFile(filepath.Join(rootDir, ".env"), []byte("TOKEN=streamed-new-life-5555\n"), 0o600))
	workMu.Lock()
	cumulative, jobIDs = nil, nil
	workMu.Unlock()
	testutil.FailErr(t, "await replaced root lifetime", awaitCredentials(t.Context(), files))
	workMu.Lock()
	if len(jobIDs) == 0 || jobIDs[0] == firstJobID {
		workMu.Unlock()
		t.Fatalf("replaced root reused joinedJobID %q (got %v)", firstJobID, jobIDs)
	}
	workMu.Unlock()
}

func runCI03FailedAliasLookupSubtest(t *testing.T) {
	// Probe mode-0 directory enforcement outside the watched tree so the probe
	// never mutates rootDir.
	probeDir := filepath.Join(t.TempDir(), "permprobe")
	testutil.FailErr(t, "mkdir permprobe", os.Mkdir(probeDir, 0o700))
	testutil.FailErr(t, "chmod 0 permprobe", os.Chmod(probeDir, 0))
	_, permErr := os.ReadDir(probeDir)
	_ = os.Chmod(probeDir, 0o700)
	if !errors.Is(permErr, os.ErrPermission) {
		t.Skip("test identity bypasses mode-0 directory permissions")
	}

	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	// Controlled registration and explicit events isolate this deterministic
	// alias-lookup failure control from competing native watcher events that
	// could widen or supersede the targeted "aliasdir/.ENV" scope.
	files.index.register = func(context.Context, string) func() { return func() {} }
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 34}
	}
	files.index.transientBackoff = time.Millisecond
	subDir := filepath.Join(rootDir, "aliasdir")
	testutil.FailErr(t, "mkdir aliasdir", os.MkdirAll(subDir, 0o700))
	testutil.FailErr(t, "write aliasdir/.env", os.WriteFile(filepath.Join(subDir, ".env"), []byte("TOKEN=alias-initial-1111\n"), 0o600))

	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	testutil.FailErr(t, "initial admit", awaitCredentials(t.Context(), files))

	testutil.FailErr(t, "rename to .ENV", os.Rename(filepath.Join(subDir, ".env"), filepath.Join(subDir, ".ENV")))
	testutil.FailErr(t, "write .ENV", os.WriteFile(filepath.Join(subDir, ".ENV"), []byte("TOKEN=alias-upper-2222\n"), 0o600))

	var deniedOnce atomic.Bool
	var chmodErrMu sync.Mutex
	var chmodErr error
	files.index.onAnchoredHook = func(stage, rel string) {
		if stage == "before_alias_lookup" && rel == "aliasdir/.env" && deniedOnce.CompareAndSwap(false, true) {
			err := os.Chmod(subDir, 0)
			chmodErrMu.Lock()
			chmodErr = err
			chmodErrMu.Unlock()
		}
	}
	t.Cleanup(func() { _ = os.Chmod(subDir, 0o700) })

	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: "aliasdir/.ENV", Kind: repochange.WorktreeChangeStructural}},
	})
	err := awaitCredentials(t.Context(), files)
	if !deniedOnce.Load() {
		t.Fatalf("failed alias lookup hook was never invoked for aliasdir/.env (await err = %v)", err)
	}
	chmodErrMu.Lock()
	gotChmodErr := chmodErr
	chmodErrMu.Unlock()
	testutil.FailErr(t, "chmod aliasdir 0 in before_alias_lookup hook", gotChmodErr)
	var issue *projectroot.CoverageIssue
	if !errors.As(err, &issue) || issue.Reason != projectroot.CoverageReasonPermissionDenied {
		t.Fatalf("failed alias lookup error = %v, want CoverageIssue(permission_denied)", err)
	}
	files.index.mu.Lock()
	stillKnown := files.index.roots[credentialRootKey("proj-1", "r1")].known["aliasdir/.env"]
	hasUpperBeforeRecovery := files.index.roots[credentialRootKey("proj-1", "r1")].known["aliasdir/.ENV"]
	files.index.mu.Unlock()
	if !stillKnown || !hasUpperBeforeRecovery {
		t.Fatalf("committed known membership after failed alias lookup: aliasdir/.env=%v aliasdir/.ENV=%v, want true/true", stillKnown, hasUpperBeforeRecovery)
	}
	var initialActiveBeforeRecovery, upperActiveBeforeRecovery bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "alias-initial-1111" && !v.Retired {
			initialActiveBeforeRecovery = true
		}
		if v.Secret() == "alias-upper-2222" && !v.Retired {
			upperActiveBeforeRecovery = true
		}
	}
	if !initialActiveBeforeRecovery || !upperActiveBeforeRecovery {
		t.Fatalf("harvest after failed alias lookup: initialActive=%v upperActive=%v, want true/true", initialActiveBeforeRecovery, upperActiveBeforeRecovery)
	}

	testutil.FailErr(t, "restore aliasdir mode", os.Chmod(subDir, 0o700))
	testutil.FailErr(t, "recover after alias permission restore", awaitCredentials(t.Context(), files))
	files.index.mu.Lock()
	r := files.index.roots[credentialRootKey("proj-1", "r1")]
	hasLower := r.known["aliasdir/.env"]
	hasUpper := r.known["aliasdir/.ENV"]
	files.index.mu.Unlock()
	if hasLower || !hasUpper {
		t.Fatalf("known after recovery: aliasdir/.env=%v aliasdir/.ENV=%v, want false/true", hasLower, hasUpper)
	}
	var sawUpperActive, sawInitialActive, sawInitialRetired bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "alias-upper-2222" && !v.Retired {
			sawUpperActive = true
		}
		if v.Secret() == "alias-initial-1111" {
			if v.Retired {
				sawInitialRetired = true
			} else {
				sawInitialActive = true
			}
		}
	}
	if !sawUpperActive || sawInitialActive || !sawInitialRetired {
		t.Fatalf("harvest after alias recovery: sawUpperActive=%v sawInitialActive=%v sawInitialRetired=%v, want true/false/true", sawUpperActive, sawInitialActive, sawInitialRetired)
	}
}

func TestCI03RootIdentityRevalidationAndConcurrentRootAddition(t *testing.T) {
	repochangetest.Acquire(t)

	t.Run("failed-identity-lookup-and-different-dir-recovery-with-unchanged-epochs", func(t *testing.T) {
		files := credentialFilesFixture(t)
		parent := t.TempDir()
		rootDir := filepath.Join(parent, "attached")
		testutil.FailErr(t, "mkdir attached", os.Mkdir(rootDir, 0o700))
		testutil.FailErr(t, "seed original .env", os.WriteFile(filepath.Join(rootDir, ".env"), []byte("TOKEN=original-dir-1111\n"), 0o600))
		testutil.FailErr(t, "attach root", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
			ID: "r1", ProjectID: "proj-1", Path: rootDir, Label: "root", IsPrimary: 1, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
		}))
		files.index.register = noNativeCredentialRegistration
		files.index.coverage = func(string) repochange.CredentialWatchCoverage {
			return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 51}
		}
		files.index.transientBackoff = time.Millisecond
		t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

		testutil.FailErr(t, "initial admit", awaitCredentials(t.Context(), files))
		cur, err := files.Current(t.Context(), "proj-1")
		testutil.FailErr(t, "current while healthy", err)
		if !cur {
			t.Fatal("healthy root reported not current")
		}

		// Move rootDir aside (keeping the old directory alive so its inode cannot
		// be immediately reused) WITHOUT advancing watcher epochs: Lstat fails.
		movedAside := filepath.Join(parent, "attached-old")
		testutil.FailErr(t, "move attached dir aside", os.Rename(rootDir, movedAside))
		cur, err = files.Current(t.Context(), "proj-1")
		testutil.FailErr(t, "current after missing dir", err)
		if cur {
			t.Fatal("Current reused stale snapshot when root directory disappeared with unchanged epochs")
		}
		if awaitErr := awaitCredentials(t.Context(), files); awaitErr == nil {
			t.Fatal("Await succeeded on missing root directory")
		}

		// Recreate a DIFFERENT directory at the exact same path (guaranteed distinct
		// inode while movedAside remains alive) with a new secret.
		testutil.FailErr(t, "recreate attached dir", os.Mkdir(rootDir, 0o700))
		testutil.FailErr(t, "seed replaced .env", os.WriteFile(filepath.Join(rootDir, ".env"), []byte("TOKEN=replaced-dir-2222\n"), 0o600))
		testutil.FailErr(t, "recover replaced directory", awaitCredentials(t.Context(), files))

		var sawOldRetired, sawNewActive bool
		for _, v := range files.harvest.FileValues("proj-1") {
			if v.Secret() == "original-dir-1111" && v.Retired {
				sawOldRetired = true
			}
			if v.Secret() == "replaced-dir-2222" && !v.Retired {
				sawNewActive = true
			}
		}
		if !sawOldRetired || !sawNewActive {
			t.Fatalf("replaced directory did not retire old and harvest new binding: %+v", files.harvest.FileValues("proj-1"))
		}
	})

	t.Run("added-unready-root-during-held-current-sample", func(t *testing.T) {
		files := credentialFilesFixture(t)
		rootA := attachCredentialRoot(t, files)
		rootB := t.TempDir()
		testutil.FailErr(t, "seed root A", os.WriteFile(filepath.Join(rootA, ".env"), []byte("TOKEN=root-a-1111\n"), 0o600))
		testutil.FailErr(t, "seed root B", os.WriteFile(filepath.Join(rootB, ".env"), []byte("TOKEN=root-b-2222\n"), 0o600))
		files.index.register = noNativeCredentialRegistration
		files.index.coverage = func(string) repochange.CredentialWatchCoverage {
			return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 52}
		}
		t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

		testutil.FailErr(t, "admit root A", awaitCredentials(t.Context(), files))

		// While projectCurrent samples root A outside i.mu, attach an unready root B.
		var injected atomic.Bool
		files.index.onSampleCurrent = func(rootID string) {
			if rootID == "r1" && injected.CompareAndSwap(false, true) {
				rowB := db.ProjectRoots{
					ID: "r2", ProjectID: "proj-1", Path: rootB, Label: "root-b", IsPrimary: 0, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
				}
				_ = files.queries.CreateProjectRoot(context.Background(), db.CreateProjectRootParams{
					ID: rowB.ID, ProjectID: rowB.ProjectID, Path: rowB.Path, Label: rowB.Label, IsPrimary: rowB.IsPrimary, AddedAt: rowB.AddedAt, Kind: rowB.Kind,
				})
				anchorB := openPinnedRootAnchor(rootB)
				physKeyB := repochange.PhysicalKey(rowB.Path)
				files.index.mu.Lock()
				files.index.roots[credentialRootKey(rowB.ProjectID, rowB.ID)] = newCredentialRoot(rowB, anchorB, physKeyB)
				files.index.mu.Unlock()
			}
		}

		cur, err := files.Current(t.Context(), "proj-1")
		testutil.FailErr(t, "current with concurrent added root", err)
		if !injected.Load() {
			t.Fatal("onSampleCurrent hook did not fire")
		}
		if cur {
			t.Fatal("Current returned true despite an unready root being added while sampling")
		}
		files.index.onSampleCurrent = nil

		// Await must reconcile the newly added root B before succeeding.
		testutil.FailErr(t, "await added root B", awaitCredentials(t.Context(), files))
		var sawB bool
		for _, v := range files.harvest.FileValues("proj-1") {
			if v.Secret() == "root-b-2222" && !v.Retired {
				sawB = true
			}
		}
		if !sawB {
			t.Fatal("Await returned without harvesting newly added root B")
		}
	})

	t.Run("first-admission-symlink-blocked-without-observing-target-then-admits-real-dir", func(t *testing.T) {
		files := credentialFilesFixture(t)
		parent := t.TempDir()
		outside := t.TempDir()
		testutil.FailErr(t, "seed outside target", os.WriteFile(filepath.Join(outside, ".env"), []byte("TOKEN=outside-symlink-target-9999\n"), 0o600))
		rootPath := filepath.Join(parent, "symlinked-root")
		testutil.FailErr(t, "create symlink root", os.Symlink(outside, rootPath))
		testutil.FailErr(t, "attach symlinked root", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
			ID: "r1", ProjectID: "proj-1", Path: rootPath, Label: "root", IsPrimary: 1, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
		}))
		files.index.register = noNativeCredentialRegistration
		files.index.coverage = func(string) repochange.CredentialWatchCoverage {
			return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 53}
		}
		var scans atomic.Int32
		files.index.onScan = func(string, string) { scans.Add(1) }
		t.Cleanup(func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			testutil.FailErr(t, "close index", files.closeCredentialIndex(cleanupCtx))
		})

		// First admission must refuse the symlinked root without scheduling any scan
		// or observing the symlink target.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		err := awaitCredentials(ctx, files)
		var issue *projectroot.CoverageIssue
		if !errors.As(err, &issue) {
			t.Fatalf("symlink first admission error = %v, want CoverageIssue", err)
		}
		if got := scans.Load(); got != 0 {
			t.Fatalf("symlink first admission ran %d scans, want 0", got)
		}
		if len(files.harvest.FileValues("proj-1")) != 0 {
			t.Fatalf("symlink first admission observed target values: %+v", files.harvest.FileValues("proj-1"))
		}

		// Replace symlink with a real directory containing a credential: ONE fresh
		// admission succeeds and harvests only the real directory's credential.
		testutil.FailErr(t, "remove symlink", os.Remove(rootPath))
		testutil.FailErr(t, "create real root dir", os.Mkdir(rootPath, 0o700))
		testutil.FailErr(t, "seed real .env", os.WriteFile(filepath.Join(rootPath, ".env"), []byte("TOKEN=real-root-admitted-4444\n"), 0o600))
		testutil.FailErr(t, "admit real directory", awaitCredentials(ctx, files))
		if got := scans.Load(); got != 1 {
			t.Fatalf("real directory admission ran %d scans, want 1", got)
		}
		vals := files.harvest.FileValues("proj-1")
		if len(vals) != 1 || vals[0].Secret() != "real-root-admitted-4444" {
			t.Fatalf("real directory values = %+v, want only real-root-admitted-4444", vals)
		}
	})
}

func TestCI03ProductionPathOverlappingBurstAndPostCutRotation(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	buildEightDirNestedCheckoutFixture(t, rootDir)
	files.index.register = noNativeCredentialRegistration
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 61}
	}
	files.startCredentialIndex()
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(cleanupCtx))
	})
	testutil.FailErr(t, "cold admit", awaitCredentials(t.Context(), files))

	// Hold an active scan on worktrees/c so overlapping scopes published via
	// normal repochange.Notify accumulate into one pending batch.
	atInitialHold, releaseInitialHoldCh := make(chan struct{}), make(chan struct{})
	releaseInitialHold := sync.OnceFunc(func() { close(releaseInitialHoldCh) })
	t.Cleanup(releaseInitialHold)

	atFrozenBatch, releaseFrozenBatchCh := make(chan struct{}), make(chan struct{})
	releaseFrozenBatch := sync.OnceFunc(func() { close(releaseFrozenBatchCh) })
	t.Cleanup(releaseFrozenBatch)

	var holdInitialOnce, holdFrozenOnce sync.Once
	var worktreesScans atomic.Int32
	var rotatedRelMu sync.Mutex
	var rotatedRel string
	var postCutScans atomic.Int32

	files.index.onScan = func(_, rel string) {
		if rel == "worktrees/c" {
			holdInitialOnce.Do(func() {
				close(atInitialHold)
				<-releaseInitialHoldCh
			})
		}
		if rel == "worktrees" {
			worktreesScans.Add(1)
		}
		rotatedRelMu.Lock()
		target := rotatedRel
		rotatedRelMu.Unlock()
		if target != "" && rel == target {
			postCutScans.Add(1)
		}
	}
	files.index.onAnchoredHook = func(stage, rel string) {
		// Select whichever candidate actually completed observation first in
		// filesystem order during the frozen "worktrees" batch, and hold
		// BEFORE that batch settles so the rotation is published mid-batch.
		if stage == "after_observe" && worktreesScans.Load() > 0 && strings.HasPrefix(rel, "worktrees/") {
			holdFrozenOnce.Do(func() {
				rotatedRelMu.Lock()
				rotatedRel = rel
				rotatedRelMu.Unlock()
				close(atFrozenBatch)
				<-releaseFrozenBatchCh
			})
		}
	}

	// Trigger the held scan through normal notification.
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: "worktrees/c", Kind: repochange.WorktreeChangeStructural}},
	})
	testutil.AwaitClosed(t, "initial scan held", atInitialHold)

	// Publish overlapping scopes through normal repochange.Notify while held.
	for _, ch := range []repochange.WorktreeChange{
		{Path: "worktrees", Kind: repochange.WorktreeChangeStructural},
		{Path: "worktrees", Kind: repochange.WorktreeChangeStructural},
		{Path: "worktrees/a", Kind: repochange.WorktreeChangeStructural},
		{Path: "status.md", Kind: repochange.WorktreeChangeContent},
	} {
		repochange.Notify(t.Context(), repochange.Event{
			ProjectDir: rootDir,
			Kind:       repochange.WorktreeChanged,
			Source:     repochange.SourceWatcher,
			Changes:    []repochange.WorktreeChange{ch},
		})
	}
	releaseInitialHold()

	// Wait until an actual candidate observation completes inside the frozen
	// "worktrees" batch, then rotate THAT candidate and publish via normal
	// repochange.Notify BEFORE the frozen batch settles.
	testutil.AwaitClosed(t, "frozen worktrees batch observed candidate", atFrozenBatch)
	rotatedRelMu.Lock()
	chosenRel := rotatedRel
	rotatedRelMu.Unlock()
	if chosenRel == "" {
		t.Fatal("no observed candidate recorded during frozen worktrees batch")
	}
	checkoutName := strings.Split(chosenRel, "/")[1]
	testutil.FailErr(t, "rotate observed candidate mid-batch", os.WriteFile(
		filepath.Join(rootDir, filepath.FromSlash(chosenRel)),
		[]byte("TOKEN=mid-batch-rotated-7777\n"), 0o600,
	))
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: chosenRel, Kind: repochange.WorktreeChangeContent}},
	})
	releaseFrozenBatch()

	// Admission must wait for a distinct subsequent reconciliation of chosenRel
	// and retain both its retired initial value and its active rotated value.
	testutil.FailErr(t, "await post-cut rotation", awaitCredentials(t.Context(), files))
	if got := worktreesScans.Load(); got != 1 {
		t.Fatalf("overlapping burst scanned worktrees %d times, want 1", got)
	}
	if got := postCutScans.Load(); got < 1 {
		t.Fatalf("post-cut rotation scans of %q = %d, want >= 1 distinct subsequent reconciliation", chosenRel, got)
	}
	counters := rootCounters(files, "proj-1", "r1")
	if counters.BaselinePasses != 1 || counters.RepairPasses != 0 {
		t.Fatalf("overlapping burst triggered unexpected full rebuild: %+v", counters)
	}
	wantRetired := "checkout-" + checkoutName + "-initial-1111"
	var sawRetired, sawRotated bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == wantRetired && v.Retired {
			sawRetired = true
		}
		if v.Secret() == "mid-batch-rotated-7777" && !v.Retired {
			sawRotated = true
		}
	}
	if !sawRetired || !sawRotated {
		t.Fatalf("post-cut rotation missing retired(%q)/active bindings: %+v", wantRetired, files.harvest.FileValues("proj-1"))
	}
}

type awaitingSignalCredentialFiles struct {
	*credentialFiles
	onAwait func()
}

func (a *awaitingSignalCredentialFiles) Await(ctx context.Context, wait tools.CredentialWait) error {
	if a.onAwait != nil {
		a.onAwait()
	}
	return a.credentialFiles.Await(ctx, wait)
}

type ci03A4ChurnWriter struct {
	stopOnce         func()
	done             chan struct{}
	sendPulse        func(label string)
	contentEvents    *atomic.Int64
	structuralEvents *atomic.Int64
	err              func() error
}

func startCI03A4ChurnWriter(t *testing.T, rootDir string) ci03A4ChurnWriter {
	t.Helper()
	stopWriter := make(chan struct{})
	stopOnce := sync.OnceFunc(func() { close(stopWriter) })
	writerReady := make(chan struct{})
	writerDone := make(chan struct{})
	pulse := make(chan chan struct{}, 8)
	var contentEvents, structuralEvents atomic.Int64
	var writerErrMu sync.Mutex
	var writerErr error
	setWriterErr := func(err error) {
		if err == nil {
			return
		}
		writerErrMu.Lock()
		if writerErr == nil {
			writerErr = err
		}
		writerErrMu.Unlock()
	}
	sendPulse := func(label string) {
		ack := make(chan struct{})
		select {
		case pulse <- ack:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out sending writer pulse", label)
		}
		select {
		case <-ack:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out waiting for writer pulse completion", label)
		}
	}
	var readyOnce sync.Once
	go func() {
		defer close(writerDone)
		step := 0
		emit := func() {
			repochange.Notify(context.Background(), repochange.Event{
				ProjectDir: rootDir,
				Kind:       repochange.WorktreeChanged,
				Source:     repochange.SourceWatcher,
				Changes:    []repochange.WorktreeChange{{Path: "status.md", Kind: repochange.WorktreeChangeContent}},
			})
			contentEvents.Add(1)
			step++
			a := filepath.Join(rootDir, fmt.Sprintf("unrelated-%d.txt", step))
			b := filepath.Join(rootDir, fmt.Sprintf("unrelated-renamed-%d.txt", step))
			if err := os.WriteFile(a, []byte("churn"), 0o600); err != nil {
				setWriterErr(err)
			} else if err := os.Rename(a, b); err != nil {
				setWriterErr(err)
			} else if err := os.Remove(b); err != nil {
				setWriterErr(err)
			} else {
				repochange.Notify(context.Background(), repochange.Event{
					ProjectDir: rootDir,
					Kind:       repochange.WorktreeChanged,
					Source:     repochange.SourceWatcher,
					Changes: []repochange.WorktreeChange{
						{Path: filepath.Base(a), Kind: repochange.WorktreeChangeStructural},
						{Path: filepath.Base(b), Kind: repochange.WorktreeChangeStructural},
					},
				})
				structuralEvents.Add(1)
			}
			readyOnce.Do(func() { close(writerReady) })
		}
		emit()
		for {
			select {
			case <-stopWriter:
				return
			case ack := <-pulse:
				emit()
				close(ack)
			}
		}
	}()
	t.Cleanup(func() {
		stopOnce()
		select {
		case <-writerDone:
		case <-time.After(5 * time.Second):
			t.Error("unrelated writer did not stop within cleanup bound")
		}
	})
	testutil.AwaitClosed(t, "writer started", writerReady)
	return ci03A4ChurnWriter{
		stopOnce:         stopOnce,
		done:             writerDone,
		sendPulse:        sendPulse,
		contentEvents:    &contentEvents,
		structuralEvents: &structuralEvents,
		err: func() error {
			writerErrMu.Lock()
			defer writerErrMu.Unlock()
			return writerErr
		},
	}
}

func TestCI03ProductionPathA4CoordinatorAndCommandUnderActiveChurn(t *testing.T) {
	t.Run("deterministic-writer", func(t *testing.T) {
		runCI03A4DeterministicChurn(t)
	})
}

func configureCI03A4CommandFixture(t *testing.T, f *programtest.Fixture, files *credentialFiles) <-chan struct{} {
	t.Helper()
	testutil.FailErr(t, "register command on executor registry", f.Runtime.Registry.Register("command", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return f.Runtime.Run(ctx, "command", args, tc)
	}))
	cmdEnteredAwait := make(chan struct{})
	var cmdAwaitOnce sync.Once
	cmdFiles := &awaitingSignalCredentialFiles{
		credentialFiles: files,
		onAwait:         func() { cmdAwaitOnce.Do(func() { close(cmdEnteredAwait) }) },
	}
	prevConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		if prevConfigure != nil {
			prevConfigure(tc)
		}
		tc.Identity.ProjectID = "proj-1"
		tc.Effects.CredentialFiles = cmdFiles
	}
	return cmdEnteredAwait
}

func runCI03A4DeterministicChurn(t *testing.T) {
	repochangetest.Acquire(t)
	t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	f := programtest.New(t, programtest.Options{})
	rootDir := f.Dir
	buildEightDirNestedCheckoutFixture(t, rootDir)

	files := credentialFilesFixture(t)
	testutil.FailErr(t, "attach programtest root", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r1", ProjectID: "proj-1", Path: rootDir, Label: "root", IsPrimary: 1, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
	}))
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 62}
	}
	files.index.register = func(context.Context, string) func() { return func() {} }
	files.startCredentialIndex()
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(cleanupCtx))
	})

	cmdEnteredAwait := configureCI03A4CommandFixture(t, f, files)

	writer := startCI03A4ChurnWriter(t, rootDir)

	var withhold atomic.Bool
	admitted := make(chan struct{})
	provider, sent := replayProvider(t, files, admitted, &withhold)
	atBaseline, releaseBaselineCh := make(chan struct{}), make(chan struct{})
	releaseBaseline := sync.OnceFunc(func() { close(releaseBaselineCh) })
	t.Cleanup(releaseBaseline)

	atCmdHold, releaseCmdHoldCh := make(chan struct{}), make(chan struct{})
	releaseCmdHold := sync.OnceFunc(func() { close(releaseCmdHoldCh) })
	t.Cleanup(releaseCmdHold)
	var cmdHoldArmed atomic.Bool
	var holdBaselineOnce, holdCmdOnce sync.Once
	files.index.onScan = func(_, rel string) {
		if rel == "." {
			holdBaselineOnce.Do(func() {
				close(atBaseline)
				<-releaseBaselineCh
			})
		}
		if cmdHoldArmed.Load() && rel == "worktrees/b" {
			holdCmdOnce.Do(func() {
				close(atCmdHold)
				<-releaseCmdHoldCh
			})
		}
	}

	req := modelcall.CompletionRequest{
		Model: "replay-model",
		Debug: modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "coord-a4", RootSessionID: "coord-a4", CallID: "call-a4"},
		Messages: []api.Message{{
			Role:    api.MessageRoleUser,
			Content: "Status check with synthetic secret checkout-a-initial-1111 in prompt.",
		}},
	}
	coordDone := make(chan error, 1)
	go func() {
		_, err := provider.Complete(t.Context(), req)
		coordDone <- err
	}()
	testutil.AwaitClosed(t, "provider entered credential admission", admitted)
	testutil.AwaitClosed(t, "baseline scan active during provider admission", atBaseline)
	beforeCoordContent := writer.contentEvents.Load()
	beforeCoordStruct := writer.structuralEvents.Load()
	writer.sendPulse("provider admission overlap")
	if writer.contentEvents.Load() <= beforeCoordContent || writer.structuralEvents.Load() <= beforeCoordStruct {
		t.Fatalf("deterministic pulse did not advance provider overlap counters")
	}
	releaseBaseline()
	testutil.FailErr(t, "screened provider dispatch under active churn", testutil.Receive(t, "provider completion", coordDone))
	sentReq := testutil.Receive(t, "recorded provider request", sent)
	if len(sentReq.Messages) == 0 || strings.Contains(sentReq.Messages[0].Content, "checkout-a-initial-1111") || !strings.Contains(sentReq.Messages[0].Content, "Status check") {
		t.Fatalf("provider request screening failed: %+v", sentReq.Messages)
	}

	cmdHoldArmed.Store(true)
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: "worktrees/b", Kind: repochange.WorktreeChangeStructural}},
	})
	testutil.AwaitClosed(t, "pending reconciliation active for command admission", atCmdHold)

	type cmdResult struct {
		out string
		err error
	}
	cmdDone := make(chan cmdResult, 1)
	go func() {
		out, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": `printf "command-probe-ok\n"`}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			return f.Runtime.Executor.Invoke(ctx, "command", args, tc)
		})
		cmdDone <- cmdResult{out: out, err: err}
	}()
	select {
	case <-cmdEnteredAwait:
	case res := <-cmdDone:
		t.Fatalf("programtest command exited before reaching CredentialFiles.Await: out=%q err=%v", res.out, res.err)
	case <-time.After(5 * time.Second):
		t.Fatal("programtest command did not reach CredentialFiles.Await within timeout")
	}
	beforeCmdContent := writer.contentEvents.Load()
	beforeCmdStruct := writer.structuralEvents.Load()
	writer.sendPulse("command admission overlap")
	if writer.contentEvents.Load() <= beforeCmdContent || writer.structuralEvents.Load() <= beforeCmdStruct {
		t.Fatalf("deterministic pulse did not advance command overlap counters")
	}
	releaseCmdHold()
	select {
	case res := <-cmdDone:
		testutil.FailErr(t, "real command dispatch under active churn", res.err)
		if !strings.Contains(res.out, "command-probe-ok") {
			t.Fatalf("command output = %q, want command-probe-ok", res.out)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("real command did not complete within timeout after releasing admission hold")
	}

	writer.stopOnce()
	select {
	case <-writer.done:
	case <-time.After(5 * time.Second):
		t.Fatal("unrelated writer did not shut down within timeout")
	}
	testutil.FailErr(t, "unrelated writer filesystem operations", writer.err())

	testutil.FailErr(t, "final warm settle", awaitCredentials(t.Context(), files))
	counters := rootCounters(files, "proj-1", "r1")
	if counters.BaselinePasses != 1 || counters.RepairPasses != 0 || counters.EpochOnlySteps == 0 {
		t.Fatalf("A4(deterministic-writer) counters = %+v, want baseline=1 repair=0 epochOnly>0 (no root rebuild under churn)", counters)
	}
}

func TestCI03TargetedSpellingAndWideParentCaching(t *testing.T) {
	repochangetest.Acquire(t)

	t.Run("old-spelling-only-delivery-and-ancestor-case-rename", runCI03OldSpellingSubtest)
	t.Run("multiple-targeted-candidates-in-wide-parent-single-enum", runCI03WideParentSubtest)
	t.Run("unresolved-successful-lookup-fails-closed-and-reconciles", runCI03UnresolvedLookupSubtest)
	t.Run("unicode-nfc-nfd-alias-resolves-by-identity", runCI03UnicodeAliasSubtest)
}

func runCI03OldSpellingSubtest(t *testing.T) {
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	probeLower := filepath.Join(rootDir, "caseprobe")
	testutil.FailErr(t, "write caseprobe", os.WriteFile(probeLower, []byte("1"), 0o600))
	_, upperErr := os.Lstat(filepath.Join(rootDir, "CASEPROBE"))
	_ = os.Remove(probeLower)
	if upperErr != nil {
		t.Skip("case-sensitive filesystem: old-spelling rename is tested as absence")
	}

	subDir := filepath.Join(rootDir, "sub")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(subDir, 0o700))
	testutil.FailErr(t, "seed sub/.env", os.WriteFile(filepath.Join(subDir, ".env"), []byte("TOKEN=old-spell-init-1111\n"), 0o600))

	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 71}
	}
	files.index.register = func(context.Context, string) func() { return func() {} }
	files.startCredentialIndex()
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(cleanupCtx))
	})
	testutil.FailErr(t, "initial admit", files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1"}))

	testutil.FailErr(t, "rename leaf", os.Rename(filepath.Join(subDir, ".env"), filepath.Join(subDir, ".ENV")))
	testutil.FailErr(t, "rotate renamed leaf", os.WriteFile(filepath.Join(subDir, ".ENV"), []byte("TOKEN=old-spell-rot-2222\n"), 0o600))
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: "sub/.env", Kind: repochange.WorktreeChangeStructural}},
	})
	testutil.FailErr(t, "await old-spelling-only delivery", files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1"}))

	var sawOldRetired, sawNewActive bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "old-spell-init-1111" && v.Retired {
			sawOldRetired = true
		}
		if v.Secret() == "old-spell-rot-2222" && !v.Retired {
			sawNewActive = true
		}
	}
	if !sawOldRetired || !sawNewActive {
		t.Fatalf("old-spelling-only delivery missed rotated value or retirement: %+v", files.harvest.FileValues("proj-1"))
	}
	files.index.mu.Lock()
	r := files.index.roots[credentialRootKey("proj-1", "r1")]
	hasLower, hasUpper := r.known["sub/.env"], r.known["sub/.ENV"]
	files.index.mu.Unlock()
	if hasLower || !hasUpper {
		t.Fatalf("known after old-spelling leaf rename: sub/.env=%v sub/.ENV=%v, want false/true", hasLower, hasUpper)
	}

	upperDir := filepath.Join(rootDir, "SUB")
	testutil.FailErr(t, "rename ancestor", os.Rename(subDir, upperDir))
	testutil.FailErr(t, "rotate under renamed ancestor", os.WriteFile(filepath.Join(upperDir, ".ENV"), []byte("TOKEN=ancestor-rot-3333\n"), 0o600))
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: "sub/.ENV", Kind: repochange.WorktreeChangeStructural}},
	})
	testutil.FailErr(t, "await ancestor-spelling delivery", files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1"}))

	var sawAncestorRot bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "ancestor-rot-3333" && !v.Retired {
			sawAncestorRot = true
		}
	}
	if !sawAncestorRot {
		t.Fatalf("ancestor-spelling delivery missed rotated value: %+v", files.harvest.FileValues("proj-1"))
	}
	files.index.mu.Lock()
	hasOldAnc, hasNewAnc := r.known["sub/.ENV"], r.known["SUB/.ENV"]
	files.index.mu.Unlock()
	if hasOldAnc || !hasNewAnc {
		t.Fatalf("known after ancestor rename: sub/.ENV=%v SUB/.ENV=%v, want false/true", hasOldAnc, hasNewAnc)
	}
}

func runCI03WideParentSubtest(t *testing.T) {
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	wideDir := filepath.Join(rootDir, "wide")
	testutil.FailErr(t, "mkdir wide", os.MkdirAll(wideDir, 0o700))
	for idx := range 300 {
		testutil.FailErr(t, "seed ordinary", os.WriteFile(filepath.Join(wideDir, fmt.Sprintf("item-%03d.txt", idx)), []byte("x"), 0o600))
	}
	targets := []string{".env.a", ".env.b", ".env.c", ".env.d"}
	for _, name := range targets {
		testutil.FailErr(t, "seed "+name, os.WriteFile(filepath.Join(wideDir, name), []byte("TOKEN=init-"+name+"-1111\n"), 0o600))
	}
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 72}
	}
	files.index.register = func(context.Context, string) func() { return func() {} }
	files.startCredentialIndex()
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(cleanupCtx))
	})
	var lastRetained atomic.Int64
	lastRetained.Store(-1)
	files.index.onSpellingRetained = func(retained int) { lastRetained.Store(int64(retained)) }
	testutil.FailErr(t, "initial admit", files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1"}))
	if got := lastRetained.Load(); got != 0 {
		t.Fatalf("ordinary-heavy full walk retained %d spelling entries, want 0", got)
	}

	before := rootCounters(files, "proj-1", "r1")
	var workCallbacks atomic.Int32
	files.index.onWorkUnit = func(_, _, _ string, _ uint64) { workCallbacks.Add(1) }

	changes := make([]repochange.WorktreeChange, 0, len(targets))
	for _, name := range targets {
		testutil.FailErr(t, "rotate "+name, os.WriteFile(filepath.Join(wideDir, name), []byte("TOKEN=rot-"+name+"-2222\n"), 0o600))
		changes = append(changes, repochange.WorktreeChange{Path: "wide/" + name, Kind: repochange.WorktreeChangeContent})
	}
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    changes,
	})
	testutil.FailErr(t, "await 4 targeted candidates", files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1"}))

	after := rootCounters(files, "proj-1", "r1")
	dirDelta := after.TotalDirectories - before.TotalDirectories
	if dirDelta != 2 {
		t.Fatalf("directory enumerations for 4 targeted candidates in wide/ = %d, want 2 (1 root + 1 cached wide)", dirDelta)
	}
	if got := lastRetained.Load(); got <= 0 || got > int64(len(targets)+1) {
		t.Fatalf("targeted wide-parent batch retained %d spelling entries, want in [1, %d]", got, len(targets)+1)
	}
	if workCallbacks.Load() < 3 {
		t.Fatalf("expected progress callbacks for wide ReadDir chunks + candidates, got %d", workCallbacks.Load())
	}
	active := map[string]bool{}
	for _, v := range files.harvest.FileValues("proj-1") {
		if !v.Retired {
			active[v.Secret()] = true
		}
	}
	for _, name := range targets {
		want := "rot-" + name + "-2222"
		if !active[want] {
			t.Fatalf("missing rotated candidate %q in active bindings: %v", want, active)
		}
	}
}

func runCI03UnresolvedLookupSubtest(t *testing.T) {
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	subDir := filepath.Join(rootDir, "sub")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(subDir, 0o700))
	envPath := filepath.Join(subDir, ".env")
	testutil.FailErr(t, "seed sub/.env", os.WriteFile(envPath, []byte("TOKEN=unresolved-init-1111\n"), 0o600))

	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 73}
	}
	files.index.register = func(context.Context, string) func() { return func() {} }
	files.index.transientBackoff = time.Millisecond
	files.startCredentialIndex()
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(cleanupCtx))
	})
	testutil.FailErr(t, "initial admit", files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1"}))

	var hookFired atomic.Bool
	var repairTriggered atomic.Bool
	var hookErr atomic.Value
	files.index.onAnchoredHook = func(stage, rel string) {
		if stage == "before_canonical_resolve" && rel == "sub/.env" && hookFired.CompareAndSwap(false, true) {
			if err := os.Remove(envPath); err != nil {
				hookErr.Store(err)
			}
		}
	}
	files.index.onScan = func(_, scope string) {
		if hookFired.Load() && scope == "." && repairTriggered.CompareAndSwap(false, true) {
			if err := os.WriteFile(envPath, []byte("TOKEN=unresolved-rot-2222\n"), 0o600); err != nil {
				hookErr.Store(err)
			}
		}
	}

	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: "sub/.env", Kind: repochange.WorktreeChangeContent}},
	})
	testutil.FailErr(t, "await repair after unresolved lookup", files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1"}))
	if raw := hookErr.Load(); raw != nil {
		t.Fatalf("hook error: %v", raw)
	}
	if !hookFired.Load() || !repairTriggered.Load() {
		t.Fatalf("expected unresolved lookup to trigger full repair: hookFired=%v repairTriggered=%v", hookFired.Load(), repairTriggered.Load())
	}
	var sawNew bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "unresolved-rot-2222" && !v.Retired {
			sawNew = true
		}
	}
	if !sawNew {
		t.Fatalf("expected rotated secret after repair, got %+v", files.harvest.FileValues("proj-1"))
	}

	files.index.onAnchoredHook = nil
	files.index.onScan = nil
	testutil.FailErr(t, "remove sub/.env", os.Remove(envPath))
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: "sub/.env", Kind: repochange.WorktreeChangeStructural}},
	})
	testutil.FailErr(t, "await genuine deletion", files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1"}))
	for _, v := range files.harvest.FileValues("proj-1") {
		if !v.Retired {
			t.Fatalf("expected all values retired after genuine deletion, still active: %+v", v)
		}
	}
}

func runCI03UnicodeAliasSubtest(t *testing.T) {
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	nfdName := "cafe\u0301"
	nfcName := "caf\u00e9"
	probeNFD := filepath.Join(rootDir, nfdName+"-probe")
	testutil.FailErr(t, "write nfd probe", os.WriteFile(probeNFD, []byte("1"), 0o600))
	_, nfcErr := os.Lstat(filepath.Join(rootDir, nfcName+"-probe"))
	_ = os.Remove(probeNFD)
	if nfcErr != nil {
		t.Skip("filesystem is Unicode normalization-sensitive")
	}

	nfdDir := filepath.Join(rootDir, nfdName)
	testutil.FailErr(t, "mkdir nfd dir", os.MkdirAll(nfdDir, 0o700))
	envPath := filepath.Join(nfdDir, ".env")
	testutil.FailErr(t, "seed nfd .env", os.WriteFile(envPath, []byte("TOKEN=unicode-init-1111\n"), 0o600))

	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 74}
	}
	files.index.register = func(context.Context, string) func() { return func() {} }
	files.startCredentialIndex()
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(cleanupCtx))
	})
	testutil.FailErr(t, "initial admit", files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1"}))

	testutil.FailErr(t, "rotate nfd .env", os.WriteFile(envPath, []byte("TOKEN=unicode-rot-2222\n"), 0o600))
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: nfcName + "/.env", Kind: repochange.WorktreeChangeContent}},
	})
	testutil.FailErr(t, "await nfc alias delivery", files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1"}))

	var sawOldRetired, sawNewActive bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "unicode-init-1111" && v.Retired {
			sawOldRetired = true
		}
		if v.Secret() == "unicode-rot-2222" && !v.Retired {
			sawNewActive = true
		}
	}
	if !sawOldRetired || !sawNewActive {
		t.Fatalf("unicode NFC->NFD delivery missed rotated value or retirement: %+v", files.harvest.FileValues("proj-1"))
	}

	testutil.FailErr(t, "remove nfd .env", os.Remove(envPath))
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: nfcName + "/.env", Kind: repochange.WorktreeChangeStructural}},
	})
	testutil.FailErr(t, "await nfc deletion of nfd .env", files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1"}))
	for _, v := range files.harvest.FileValues("proj-1") {
		if !v.Retired {
			t.Fatalf("expected all values retired after NFC deletion of NFD .env, still active: %+v", v)
		}
	}
	files.index.mu.Lock()
	r := files.index.roots[credentialRootKey("proj-1", "r1")]
	knownLen := len(r.known)
	files.index.mu.Unlock()
	if knownLen != 0 {
		t.Fatalf("expected known membership cleared after NFC deletion, got %d entries", knownLen)
	}

	testutil.FailErr(t, "reseed nfd .env", os.WriteFile(envPath, []byte("TOKEN=unicode-dir-3333\n"), 0o600))
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: nfcName, Kind: repochange.WorktreeChangeStructural}},
	})
	testutil.FailErr(t, "await reseed via nfc dir", files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1"}))
	var sawDirReseedActive bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "unicode-dir-3333" && !v.Retired {
			sawDirReseedActive = true
		}
	}
	if !sawDirReseedActive {
		t.Fatalf("expected unicode-dir-3333 active after NFC dir reseed before deletion, got %+v", files.harvest.FileValues("proj-1"))
	}
	files.index.mu.Lock()
	hasNFDKey := r.known[nfdName+"/.env"]
	files.index.mu.Unlock()
	if !hasNFDKey {
		t.Fatalf("expected NFD key %q present in known after NFC dir reseed before deletion", nfdName+"/.env")
	}
	testutil.FailErr(t, "remove reseeded nfd .env", os.Remove(envPath))
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootDir,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Changes:    []repochange.WorktreeChange{{Path: nfcName, Kind: repochange.WorktreeChangeStructural}},
	})
	testutil.FailErr(t, "await dir-alias deletion", files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1"}))
	for _, v := range files.harvest.FileValues("proj-1") {
		if !v.Retired {
			t.Fatalf("expected all values retired after surviving NFC dir reconciliation, still active: %+v", v)
		}
	}
	files.index.mu.Lock()
	knownLen = len(r.known)
	files.index.mu.Unlock()
	if knownLen != 0 {
		t.Fatalf("expected known membership cleared after surviving NFC dir reconciliation, got %d entries", knownLen)
	}
}
