package sessions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestCI06A2A4DuplicateNotificationsVsGenuineLossControl verifies:
//   - >=75 actual covered duplicate notifications interleaved with per-producer
//     and mixed churn add zero extra discovery walks (asserted per producer and mixed).
//   - >=75 genuine loss notifications with corresponding LossEpoch advances
//     within one controlled admission episode distinguish the 2 in-repair
//     invalidations, dispatch ZERO HTTP requests to a real recipient while
//     degraded, and recover cleanly once coverage restores.
//   - Holding delivery on one stream after epoch reservation while the other
//     stream progresses proves the delay with a barrier, observes the pre-cut
//     value first, and never dispatches a stale HTTP send after post-observation
//     rotation.
func TestCI06A2A4DuplicateNotificationsVsGenuineLossControl(t *testing.T) {
	t.Run("75-covered-duplicates-interleaved-per-producer-and-mixed", runCI06CoveredDuplicatesMatrix)
	t.Run("75-genuine-loss-transitions-and-real-recipient-zero-dispatch", runCI06GenuineLossControl)
	t.Run("delayed-single-stream-delivery-and-post-observation-rotation", runCI06DelayedSingleStreamControl)
}

func runCI06CoveredDuplicatesMatrix(t *testing.T) {
	repochangetest.Acquire(t)
	t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	buildEightDirFixture(t, root)
	var scanCalls atomic.Int64
	files.index.onScan = func(_, _ string) { scanCalls.Add(1) }
	files.startCredentialIndex()
	t.Cleanup(func() {
		testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background()))
		repochange.CloseRoot(root)
	})

	testutil.FailErr(t, "initial cold await", awaitCredentials(t.Context(), files))
	waitForBounded(t, "credential watcher complete", 15*time.Second, func() bool {
		return repochange.CredentialCoverage(root).Complete
	})
	afterBaselineScans := scanCalls.Load()
	beforeCounters := rootCounters(files, "proj-1", "r1")
	if beforeCounters.BaselinePasses != 1 || beforeCounters.RepairPasses != 0 {
		t.Fatalf("initial counters = %+v, want baseline=1 repair=0", beforeCounters)
	}

	var totalDuplicates, totalChurn int
	prevEpochOnly := beforeCounters.EpochOnlySteps

	// Exercise each producer alone interleaved with covered duplicates,
	// asserting zero extra walks and monotonic epoch-only steps per producer.
	producers := []struct {
		name string
		src  repochange.Source
	}{
		{name: "watcher", src: repochange.SourceWatcher},
		{name: "mutation", src: repochange.SourceMutation},
		{name: "git_host", src: repochange.SourceGitHost},
	}
	for _, p := range producers {
		for range 20 {
			repochange.NotifyCoverageResync(t.Context(), root)
			totalDuplicates++
			repochange.Notify(t.Context(), repochange.Event{
				ProjectDir: root, Kind: repochange.WorktreeChanged, Source: p.src,
				Changes: []repochange.WorktreeChange{{Path: "status.md", Kind: repochange.WorktreeChangeContent}},
			})
			totalChurn++
		}
		testutil.FailErr(t, "await after "+p.name+" interleaved burst", awaitCredentials(t.Context(), files))
		if got := scanCalls.Load(); got != afterBaselineScans {
			t.Fatalf("producer %s interleaved with duplicates caused extra walks: before=%d after=%d", p.name, afterBaselineScans, got)
		}
		c := rootCounters(files, "proj-1", "r1")
		if c.BaselinePasses != 1 || c.RepairPasses != 0 || c.EpochOnlySteps <= prevEpochOnly {
			t.Fatalf("producer %s counters = %+v, want baseline=1 repair=0 epochOnly>%d", p.name, c, prevEpochOnly)
		}
		prevEpochOnly = c.EpochOnlySteps
	}

	// Mixed producers interleaved with covered duplicates.
	for i := range 20 {
		repochange.NotifyCoverageResync(t.Context(), root)
		totalDuplicates++
		repochange.Notify(t.Context(), repochange.Event{
			ProjectDir: root, Kind: repochange.WorktreeChanged, Source: producers[i%len(producers)].src,
			Changes: []repochange.WorktreeChange{{Path: "status.md", Kind: repochange.WorktreeChangeContent}},
		})
		totalChurn++
	}
	if totalDuplicates < 75 || totalChurn < 75 {
		t.Fatalf("unexpected matrix counts: duplicates=%d churn=%d", totalDuplicates, totalChurn)
	}
	testutil.FailErr(t, "await after mixed interleaved burst", awaitCredentials(t.Context(), files))
	if got := scanCalls.Load(); got != afterBaselineScans {
		t.Fatalf("mixed interleaved burst caused extra walks: before=%d after=%d", afterBaselineScans, got)
	}
	afterCounters := rootCounters(files, "proj-1", "r1")
	if afterCounters.BaselinePasses != 1 || afterCounters.RepairPasses != 0 || afterCounters.EpochOnlySteps <= prevEpochOnly {
		t.Fatalf("mixed counters = %+v, want baseline=1 repair=0 epochOnly>%d", afterCounters, prevEpochOnly)
	}
}

func runCI06GenuineLossControl(t *testing.T) {
	repochangetest.Acquire(t)
	t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))

	files, rt := ci06CredentialRuntime(t)
	attachedRoot := attachCredentialRoot(t, files)
	root := gitrepo.CanonicalDir(attachedRoot)
	buildEightDirFixture(t, root)

	var lossEpoch, incarnation atomic.Uint64
	incarnation.Store(201)
	var injectInRepairLoss atomic.Bool
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{
			Watching: true, Registered: true, Complete: true,
			Incarnation: incarnation.Load(), LossEpoch: lossEpoch.Load(),
		}
	}
	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	testutil.FailErr(t, "initial cold await", awaitCredentials(t.Context(), files))

	var bodyMu sync.Mutex
	var bodies []string
	coordSrv, coordCount := startCI04AnthropicBodyRecorder(t, func(body string) {
		bodyMu.Lock()
		bodies = append(bodies, body)
		bodyMu.Unlock()
	})
	coordProvider := buildCI06ScreenedAnthropicProvider(t, coordSrv.URL, rt, nil, true)

	// Deliver >=75 genuine loss notifications, each advancing LossEpoch, into
	// one controlled admission episode, then inject 2 distinct in-repair
	// invalidations during onScan.
	var invalidatedWalks, inRepairInvalidations, genuineLossTransitions atomic.Int64
	injectInRepairLoss.Store(true)
	files.index.onScan = func(_, rel string) {
		if rel == "." && injectInRepairLoss.Load() {
			invalidatedWalks.Add(1)
			inRepairInvalidations.Add(1)
			lossEpoch.Add(1)
			genuineLossTransitions.Add(1)
		}
	}
	const preAdmissionLossEvents = 75
	for range preAdmissionLossEvents {
		lossEpoch.Add(1)
		genuineLossTransitions.Add(1)
		repochange.Notify(t.Context(), repochange.Event{
			ProjectDir: root, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher,
			Changes: []repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}},
		})
	}

	const lossSentinel = "ci06-loss-recovery-sentinel-2026"
	req := modelcall.CompletionRequest{
		Model:    "claude-opus-4-7",
		Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "sess-loss", RootSessionID: "sess-loss", CallID: "call-loss-1"},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Degraded check " + lossSentinel + " synthetic-value-a-9901"}},
	}
	_, err := coordProvider.Complete(t.Context(), req)
	if !isCoverageFailure(err) {
		t.Fatalf("degraded provider Complete = %v, want coverage failure", err)
	}
	if coordCount.Load() != 0 {
		t.Fatalf("degraded admission dispatched %d HTTP requests, want 0", coordCount.Load())
	}
	if got := invalidatedWalks.Load(); got != maxInvalidatedRepairs {
		t.Fatalf("invalidated repair walks = %d, want %d", got, maxInvalidatedRepairs)
	}
	if got := inRepairInvalidations.Load(); got != maxInvalidatedRepairs {
		t.Fatalf("in-repair invalidations = %d, want %d", got, maxInvalidatedRepairs)
	}
	if got := genuineLossTransitions.Load(); got < preAdmissionLossEvents+int64(maxInvalidatedRepairs) {
		t.Fatalf("genuine loss transitions = %d, want >= %d", got, preAdmissionLossEvents+int64(maxInvalidatedRepairs))
	}

	// Repeat degraded admission through real recipient: still zero dispatch and zero auto-restart.
	_, err2 := coordProvider.Complete(t.Context(), req)
	if !isCoverageFailure(err2) || coordCount.Load() != 0 || invalidatedWalks.Load() != maxInvalidatedRepairs {
		t.Fatalf("second degraded admission: err=%v http=%d walks=%d", err2, coordCount.Load(), invalidatedWalks.Load())
	}

	// Restore coverage and verify clean recovery + redaction on real HTTP recipient.
	injectInRepairLoss.Store(false)
	incarnation.Add(1)
	_, recErr := coordProvider.Complete(t.Context(), req)
	testutil.FailErr(t, "recovered provider Complete", recErr)
	if coordCount.Load() != 1 {
		t.Fatalf("recovered HTTP count = %d, want 1", coordCount.Load())
	}
	bodyMu.Lock()
	gotBody := bodies[0]
	bodyMu.Unlock()
	if !strings.Contains(gotBody, lossSentinel) {
		t.Fatalf("recovered HTTP body missing positive payload sentinel %q (len=%d)", lossSentinel, len(gotBody))
	}
	if strings.Contains(gotBody, "synthetic-value-a-9901") {
		t.Fatalf("recovered HTTP body leaked synthetic secret (len=%d)", len(gotBody))
	}
}

func runCI06DelayedSingleStreamControl(t *testing.T) {
	repochangetest.Acquire(t)
	t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))

	// Register credential-stream delivery barrier BEFORE starting credentialIndex
	// so holding this barrier blocks ONLY credential-stream delivery after epoch
	// reservation while the worktree stream continues progressing freely.
	var holdCred atomic.Bool
	credHeld := make(chan struct{})
	releaseCredCh := make(chan struct{})
	releaseCred := sync.OnceFunc(func() { close(releaseCredCh) })
	var holdCredOnce sync.Once
	unregCred := repochange.RegisterCredentialObserver(func(_ context.Context, _ repochange.Event) {
		if holdCred.Load() {
			holdCredOnce.Do(func() { close(credHeld) })
			<-releaseCredCh
		}
	})
	t.Cleanup(unregCred)

	files, rt := ci06CredentialRuntime(t)
	attachedRoot := attachCredentialRoot(t, files)
	root := gitrepo.CanonicalDir(attachedRoot)
	buildEightDirFixture(t, root)
	sendEnteredInternalWait := make(chan struct{})
	var awaitOnce sync.Once
	// Keep the fixture-local hook immutable so late reads inside await never race cleanup.
	files.index.onAwaitWait = func(rootID, callID string) {
		if rootID == "r1" && callID == "call-rot" {
			awaitOnce.Do(func() { close(sendEnteredInternalWait) })
		}
	}
	files.startCredentialIndex()
	// Register closeCredentialIndex BEFORE releaseCred so LIFO t.Cleanup always
	// releases the delivery barrier before shutting down the index on any failure.
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(cleanupCtx))
	})
	t.Cleanup(releaseCred)

	var worktreeObserved atomic.Int64
	unregWT := repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if gitrepo.CanonicalDir(ev.ProjectDir) != root || ev.Source != repochange.SourceMutation {
			return
		}
		for _, ch := range ev.Changes {
			if ch.Path == "status.md" {
				worktreeObserved.Add(1)
				return
			}
		}
	})
	t.Cleanup(unregWT)

	initCtx, initCancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer initCancel()
	testutil.FailErr(t, "initial cold await", awaitCredentials(initCtx, files))
	waitForBounded(t, "credential watcher complete", 15*time.Second, func() bool {
		return repochange.CredentialCoverage(attachedRoot).Complete
	})

	// 1. Write pre-cut value and prove it was ACTUALLY observed into harvest
	// before rotating so the first read cannot accidentally satisfy the rotation check.
	envPath := filepath.Join(root, "worktrees", "a", "deep", ".env")
	const preCutSecret = "pre-cut-value-4411"
	testutil.FailErr(t, "pre-cut edit", os.WriteFile(envPath, []byte("FIXTURE_KEY_A="+preCutSecret+"\n"), 0o600))
	repochange.NotifyCredential(t.Context(), repochange.Event{
		ProjectDir: root, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher,
		Changes: []repochange.WorktreeChange{{Path: "worktrees/a/deep/.env", Kind: repochange.WorktreeChangeContent}},
	})
	preCutCtx, preCutCancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer preCutCancel()
	testutil.FailErr(t, "await pre-cut observation", awaitCredentials(preCutCtx, files))
	observedPreCut := false
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == preCutSecret {
			observedPreCut = true
			break
		}
	}
	if !observedPreCut {
		t.Fatalf("pre-cut secret %q was not observed in harvest before rotation", preCutSecret)
	}

	// 2. Arm single-stream delivery hold BEFORE writing the rotated file so
	// native watcher delivery cannot win the race, then publish on the
	// credential stream (reserving its epoch while holding delivery).
	holdCred.Store(true)
	const rotatedSecret = "post-cut-rotated-7741"
	testutil.FailErr(t, "post-observation rotation", os.WriteFile(envPath, []byte("FIXTURE_KEY_A="+rotatedSecret+"\n"), 0o600))
	credNotifyDone := make(chan struct{})
	go func() {
		defer close(credNotifyDone)
		repochange.NotifyCredential(t.Context(), repochange.Event{
			ProjectDir: root, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher,
			Changes: []repochange.WorktreeChange{{Path: "worktrees/a/deep/.env", Kind: repochange.WorktreeChangeContent}},
		})
	}()
	t.Cleanup(func() {
		releaseCred()
		select {
		case <-credNotifyDone:
		case <-time.After(5 * time.Second):
			t.Error("credential notify goroutine did not exit within cleanup bound")
		}
	})
	awaitClosedBounded(t, "credential stream delivery held after epoch reservation", credHeld, 5*time.Second)

	// 3. Prove the OTHER stream (worktree stream) progresses while credential
	// delivery is held. Enclose the synchronous Notify itself inside the bounded
	// harness so serialized streams fail cleanly instead of hanging.
	beforeWT := worktreeObserved.Load()
	wtNotifyDone := make(chan struct{})
	go func() {
		defer close(wtNotifyDone)
		repochange.Notify(t.Context(), repochange.Event{
			ProjectDir: root, Kind: repochange.WorktreeChanged, Source: repochange.SourceMutation,
			Changes: []repochange.WorktreeChange{{Path: "status.md", Kind: repochange.WorktreeChangeContent}},
		})
	}()
	t.Cleanup(func() {
		releaseCred()
		select {
		case <-wtNotifyDone:
		case <-time.After(5 * time.Second):
			t.Error("worktree notify goroutine did not exit within cleanup bound")
		}
	})
	awaitClosedBounded(t, "worktree stream notify returned while credential stream held", wtNotifyDone, 5*time.Second)
	waitForBounded(t, "worktree stream observed status.md mutation while credential stream held", 5*time.Second, func() bool {
		return worktreeObserved.Load() > beforeWT
	})

	// 4. Start screened HTTP send with the internal attributed credentialIndex
	// waiter barrier so we synchronize on this exact caller ("call-rot") blocking
	// inside credentialIndex.await on r1 before asserting zero stale HTTP dispatch
	// and releasing delivery.
	assertCI06DelayedSendRedactsRotatedSecret(t, rt, rotatedSecret, sendEnteredInternalWait, credNotifyDone, releaseCred)
}

func assertCI06DelayedSendRedactsRotatedSecret(
	t *testing.T,
	rt *security.Runtime,
	rotatedSecret string,
	sendEnteredInternalWait <-chan struct{},
	credNotifyDone <-chan struct{},
	releaseCred func(),
) {
	t.Helper()
	var bodyMu sync.Mutex
	var bodies []string
	coordSrv, coordCount := startCI04AnthropicBodyRecorder(t, func(body string) {
		bodyMu.Lock()
		bodies = append(bodies, body)
		bodyMu.Unlock()
	})
	coordProvider := buildCI06ScreenedAnthropicProvider(t, coordSrv.URL, rt, nil, true)
	sendCtx, sendCancel := context.WithCancel(t.Context())
	sendDone := make(chan error, 1)
	sendFinished := make(chan struct{})
	const delayedSentinel = "ci06-delayed-stream-sentinel-2026"
	go func() {
		defer close(sendFinished)
		callCtx := observability.WithCallIdentity(sendCtx, observability.CallIdentity{
			CallID:  "call-rot",
			Role:    observability.CallRoleCoordinator,
			Purpose: "ci06_delayed_single_stream",
		})
		_, err := coordProvider.Complete(callCtx, modelcall.CompletionRequest{
			Model:    "claude-opus-4-7",
			Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "sess-rot", RootSessionID: "sess-rot", CallID: "call-rot"},
			Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Verify post-cut rotation " + delayedSentinel + " " + rotatedSecret}},
		})
		sendDone <- err
	}()
	// Registered after coordSrv and closeCredentialIndex so LIFO cleanup releases
	// the hold, cancels the send, and joins sendFinished before server/index close.
	t.Cleanup(func() {
		releaseCred()
		sendCancel()
		select {
		case <-sendFinished:
		case <-time.After(5 * time.Second):
			t.Error("screened send goroutine did not exit within cleanup bound")
		}
	})
	select {
	case <-sendEnteredInternalWait:
	case err := <-sendDone:
		t.Fatalf("screened send exited before entering internal credential root wait (err=%v, http=%d)", err, coordCount.Load())
	case <-time.After(5 * time.Second):
		t.Fatal("screened send did not reach internal credential root wait within timeout")
	}
	select {
	case err := <-sendDone:
		t.Fatalf("screened send completed prematurely while credential stream delivery was held (err=%v, http=%d)", err, coordCount.Load())
	default:
	}
	if coordCount.Load() != 0 {
		t.Fatalf("stale HTTP request dispatched while credential stream delivery was held: count=%d", coordCount.Load())
	}

	releaseCred()
	awaitClosedBounded(t, "credential notify finished", credNotifyDone, 5*time.Second)
	select {
	case err := <-sendDone:
		testutil.FailErr(t, "screened send after single-stream delay release", err)
	case <-time.After(15 * time.Second):
		t.Fatal("screened send did not complete within 15s after single-stream delay release")
	}
	if coordCount.Load() != 1 {
		t.Fatalf("HTTP count after release = %d, want 1", coordCount.Load())
	}
	bodyMu.Lock()
	gotBody := bodies[len(bodies)-1]
	bodyMu.Unlock()
	if !strings.Contains(gotBody, delayedSentinel) {
		t.Fatalf("post-release HTTP body missing positive payload sentinel %q (len=%d)", delayedSentinel, len(gotBody))
	}
	if strings.Contains(gotBody, rotatedSecret) {
		t.Fatalf("post-observation rotated credential leaked into final serialized HTTP body (len=%d)", len(gotBody))
	}
}

func waitForBounded(t *testing.T, label string, timeout time.Duration, pred func() bool) {
	t.Helper()
	if pred() {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline.C:
			t.Fatalf("timed out after %s waiting for %s", timeout, label)
		case <-t.Context().Done():
			t.Fatalf("context canceled waiting for %s: %v", label, t.Context().Err())
		case <-ticker.C:
			if pred() {
				return
			}
		}
	}
}

// TestCI06A11NonrecursiveSharedWatchCapExhaustion verifies the shared 4,096
// watch registration budget across two attached roots on nonrecursive Linux
// hosts: explicit incomplete status, zero false proof, and full validation at
// expiry. Skips explicitly on recursive watch platforms (e.g., Darwin).
func TestCI06A11NonrecursiveSharedWatchCapExhaustion(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("nonrecursive 4,096 shared watch registration cap applies to Linux hosts; %s uses recursive watches", runtime.GOOS)
	}
	repochangetest.Acquire(t)
	t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))

	files := credentialFilesFixture(t)
	root1 := gitrepo.CanonicalDir(t.TempDir())
	root2 := gitrepo.CanonicalDir(t.TempDir())
	for i := range 2200 {
		testutil.FailErr(t, "mkdir root1 dir", os.MkdirAll(filepath.Join(root1, fmt.Sprintf("d%04d", i)), 0o700))
	}
	for i := range 2200 {
		testutil.FailErr(t, "mkdir root2 dir", os.MkdirAll(filepath.Join(root2, fmt.Sprintf("d%04d", i)), 0o700))
	}
	testutil.FailErr(t, "attach root1", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r1", ProjectID: "proj-1", Path: root1, Label: "root1", IsPrimary: 1, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
	}))
	testutil.FailErr(t, "attach root2", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r2", ProjectID: "proj-1", Path: root2, Label: "root2", IsPrimary: 0, AddedAt: "2026-01-01T00:00:01Z", Kind: "attached",
	}))

	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	files.index.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	testutil.FailErr(t, "initial cold await across two roots", awaitCredentials(t.Context(), files))

	cov1 := repochange.CredentialCoverage(root1)
	cov2 := repochange.CredentialCoverage(root2)
	if cov1.Complete && cov2.Complete {
		t.Fatalf("expected shared 4,096 watch budget exhaustion across 4,400 dirs; got cov1=%+v cov2=%+v", cov1, cov2)
	}
	incompleteRoot, incompleteID := root2, "r2"
	if !cov1.Complete {
		incompleteRoot, incompleteID = root1, "r1"
	}
	cov := repochange.CredentialCoverage(incompleteRoot)
	if cov.Complete || !cov.StableIncomplete {
		t.Fatalf("exhausted root coverage = %+v, want Complete=false StableIncomplete=true", cov)
	}

	beforePasses := rootPasses(t, files, "proj-1", incompleteID)
	repochange.NotifyCoverageResync(t.Context(), incompleteRoot)
	testutil.FailErr(t, "await after resync on incomplete root", awaitCredentials(t.Context(), files))
	afterResyncPasses := rootPasses(t, files, "proj-1", incompleteID)
	if afterResyncPasses <= beforePasses {
		t.Fatalf("incomplete root suppressed resync (false proof): before=%d after=%d", beforePasses, afterResyncPasses)
	}

	nowMu.Lock()
	now = now.Add(repochange.CoverageRevalidationInterval - time.Second)
	nowMu.Unlock()
	testutil.FailErr(t, "warm await before revalidation expiry", awaitCredentials(t.Context(), files))
	if got := rootPasses(t, files, "proj-1", incompleteID); got != afterResyncPasses {
		t.Fatalf("revalidated before expiry: got=%d want=%d", got, afterResyncPasses)
	}

	nowMu.Lock()
	now = now.Add(2 * time.Second)
	nowMu.Unlock()
	testutil.FailErr(t, "full revalidation at expiry", awaitCredentials(t.Context(), files))
	if got := rootPasses(t, files, "proj-1", incompleteID); got <= afterResyncPasses {
		t.Fatalf("did not run full validation at expiry: before=%d after=%d", afterResyncPasses, got)
	}
}
