package llm

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestResolveUtilityCallTimeout(t *testing.T) {
	if got := resolveUtilityCallTimeout(providerprofile.Profile{}, UtilityClassQuality); got != defaultUtilityCallTimeout {
		t.Fatalf("default budget = %v want %v", got, defaultUtilityCallTimeout)
	}
	if got := resolveUtilityCallTimeout(providerprofile.Profile{UtilityCallTimeout: time.Minute}, UtilityClassQuality); got != time.Minute {
		t.Fatalf("declared budget = %v want 1m", got)
	}
}

func TestForegroundPreemptsBackgroundWithoutReleasingItsOwnLease(t *testing.T) {
	lanes := newUtilityLanes()
	work, lateRelease, err := lanes.acquire(t.Context(), "local", true, UtilityClassBackground)
	testutil.FailErr(t, "admit background", err)
	foreground, err := lanes.acquireForeground(t.Context(), "local", true)
	testutil.FailErr(t, "admit foreground", err)
	defer foreground()
	if !errors.Is(work.Err(), context.Canceled) {
		t.Fatal("foreground did not cancel background synthesis")
	}
	lateRelease()
	lanes.mu.Lock()
	busy := lanes.lanes["local"].active > 0
	lanes.mu.Unlock()
	if !busy {
		t.Fatal("late synthesis released the foreground lease")
	}
}

func TestCanceledForegroundDoesNotPreemptSynthesis(t *testing.T) {
	lanes := newUtilityLanes()
	work, release, err := lanes.acquire(t.Context(), "local", true, UtilityClassBackground)
	testutil.FailErr(t, "admit background", err)
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = lanes.acquireForeground(ctx, "local", true)
	if !errors.Is(err, context.Canceled) || work.Err() != nil {
		t.Fatal("canceled foreground changed admitted synthesis")
	}
}

func TestLocalInferenceDriversDeclareTheColdStartBudget(t *testing.T) {
	for name, profile := range map[string]providerprofile.Profile{
		"ollama":            providerprofile.Ollama(),
		"lmstudio":          providerprofile.Lmstudio(),
		"omlx":              providerprofile.Omlx(),
		"openai-compatible": providerprofile.LocalInference(providerprofile.OpenAI()),
		"litellm-proxy":     providerprofile.Litellm(),
	} {
		t.Run(name, func(t *testing.T) {
			if profile.StreamResponseHeaderTimeout != providerprofile.LocalInferenceStreamResponseHeaderTimeout {
				t.Fatalf("stream header timeout = %v want %v", profile.StreamResponseHeaderTimeout, providerprofile.LocalInferenceStreamResponseHeaderTimeout)
			}
			if profile.CompleteResponseHeaderTimeout != providerprofile.LocalInferenceCompleteResponseHeaderTimeout {
				t.Fatalf("complete header timeout = %v want %v", profile.CompleteResponseHeaderTimeout, providerprofile.LocalInferenceCompleteResponseHeaderTimeout)
			}
			if got := resolveUtilityCallTimeout(profile, UtilityClassQuality); got != providerprofile.LocalInferenceUtilityCallTimeout {
				t.Fatalf("budget = %v want %v", got, providerprofile.LocalInferenceUtilityCallTimeout)
			}
			if got := resolveUtilityCallTimeout(profile, UtilityClassBackground); got != providerprofile.LocalInferenceBackgroundUtilityCallTimeout {
				t.Fatalf("background budget = %v want %v", got, providerprofile.LocalInferenceBackgroundUtilityCallTimeout)
			}
		})
	}
	if resolveUtilityCallTimeout(providerprofile.Fireworks(), UtilityClassQuality) != defaultUtilityCallTimeout {
		t.Fatal("a hosted driver must not take the local model-load budget")
	}
}

// blockingProvider waits for its request deadline.
type blockingProvider struct {
	stubCuratorProvider
}

func (p *blockingProvider) Complete(ctx context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// Fallback attempts receive a fresh deadline.
func TestUtilityFallbackGetsItsOwnBudgetAfterTheLiteAttemptExpires(t *testing.T) {
	lite := &blockingProvider{stubCuratorProvider: stubCuratorProvider{id: "lite", budget: 20 * time.Millisecond}}
	coordinator := &stubCuratorProvider{id: "coord", responses: []string{"fallback answer"}}

	r := newTestRegistrySummarizer(t, lite)
	testutil.FailErr(t, "Register coordinator", r.Registry.Register(coordinator))
	r.Policy = newPolicyFixture(t, ModelPolicy{
		Lite:        ModelRef{ProviderID: "lite", Model: "lite"},
		Coordinator: ModelRef{ProviderID: "coord", Model: "coord"},
	})

	out, err := r.SummarizeRequired(context.Background(), "system", "user", 100)
	testutil.FailErr(t, "SummarizeRequired", err)
	if out != "fallback answer" {
		t.Fatalf("content = %q want the fallback provider's answer", out)
	}
}

// Canceled admission creates no usage receipt.
func TestUtilityCallOnADeadContextOpensNoReceipt(t *testing.T) {
	ledger := &receiptLedgerTracker{}
	r := newTestRegistrySummarizer(t, &blockingProvider{stubCuratorProvider: stubCuratorProvider{id: "lite"}})
	r.Cost = ledger
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := r.SummarizeRequired(ctx, "system", "user", 100); err == nil {
		t.Fatal("summarize on a canceled context returned no error")
	}
	ledger.assertOps(t)
}

type dollarCall struct{}

func (dollarCall) EstimateCost(string, string, cost.TokenUsage) (cost.CostEstimate, error) {
	return cost.CostEstimate{EstimatedUSD: 1, Currency: "USD"}, nil
}
func (dollarCall) NoCharge(string, string) bool { return false }

func TestWH07ProviderRequiresAttributedReceiptBeforeDispatch(t *testing.T) {
	ctx := t.Context()
	db := testdbfixture.Open(t, "watch-provider.db")
	project := testdbseed.DefaultProjectID
	testdbseed.InsertSession(t, db, "root", project)
	testdbseed.InsertChildSession(t, db, "child", "root")
	testdbseed.InsertWorkerJob(t, db, "work", "child")
	_, err := db.ExecContext(ctx, `INSERT INTO watch_runs(run_id,watch_id,project_id,run_key,status,session_id,scheduled_for,created_at)
 VALUES('first','removed',?,'manual:first','running','root','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`, project)
	testutil.FailErr(t, "admitted execution", err)
	_, err = db.ExecContext(ctx, "UPDATE worker_jobs SET status='running',parent_session_id='root' WHERE id='work'")
	testutil.FailErr(t, "start worker", err)
	provider := &costUsageProvider{stubCuratorProvider: stubCuratorProvider{id: "lite", responses: []string{"summary"}}, usage: modelcall.TokenUsage{PromptTokens: 100, CompletionTokens: 10}}
	r := newTestRegistrySummarizer(t, provider)
	invoke := func(id, parent string) error {
		callCtx := curationctx.WithSession(cost.WithRequiredLedger(ctx, "first"), curationctx.Session{SessionID: id, ParentSessionID: parent, ProjectID: project})
		_, err := r.completeUtility(callCtx, provider, "lite", modelcall.CompletionRequest{Model: "lite"})
		return err
	}
	if err := invoke("root", ""); !errors.Is(err, cost.ErrWatchAccounting) || provider.calls != 0 {
		t.Fatalf("missing ledger calls=%d err=%v", provider.calls, err)
	}
	r.Cost = cost.NewSQLTracker(db, dollarCall{})
	testutil.FailErr(t, "coordinator provider", invoke("root", ""))
	if err := invoke("child", "root"); !errors.Is(err, cost.ErrWatchAccounting) || provider.calls != 1 {
		t.Fatalf("unrelated worker calls=%d err=%v", provider.calls, err)
	}
	_, err = db.ExecContext(ctx, "INSERT INTO watch_run_workers(job_id,run_id) VALUES('work','first')")
	testutil.FailErr(t, "bind worker", err)
	testutil.FailErr(t, "worker provider", invoke("child", "root"))
	if err := invoke("root", ""); !errors.Is(err, cost.ErrWatchAccounting) || provider.calls != 2 {
		t.Fatalf("ceiling calls=%d err=%v", provider.calls, err)
	}
	spend, err := cost.ActiveWatchSpend(ctx, db, "root")
	if err != nil || spend.NanoUSD != 2_000_000_000 {
		t.Fatalf("ledger %+v, %v", spend, err)
	}
}

func awaitForegroundWaiter(t *testing.T, lanes *utilityLanes, id string) {
	t.Helper()
	testutil.WaitFor(t, "the foreground request enters admission", func() bool {
		lanes.mu.Lock()
		defer lanes.mu.Unlock()
		lane := lanes.lanes[id]
		return lane != nil && lane.foregroundWaiting > 0
	})
}

func TestAdmissionPrioritizesWaitingForeground(t *testing.T) {
	lanes := newUtilityLanes()
	_, release, err := lanes.acquire(t.Context(), "local", true, UtilityClassQuality)
	testutil.FailErr(t, "hold utility", err)
	t.Cleanup(release)
	utility := make(chan func(), 1)
	go func() {
		_, done, err := lanes.acquire(t.Context(), "local", true, UtilityClassRequested)
		if err != nil {
			t.Error(err)
			return
		}
		utility <- done
	}()
	testutil.WaitFor(t, "the utility request waits first", func() bool {
		lanes.mu.Lock()
		defer lanes.mu.Unlock()
		lane := lanes.lanes["local"]
		return lane != nil && len(lane.backgroundQueue) > 0
	})
	foreground := make(chan func(), 1)
	go func() {
		done, err := lanes.acquireForeground(t.Context(), "local", true)
		if err != nil {
			t.Error(err)
			return
		}
		foreground <- done
	}()
	awaitForegroundWaiter(t, lanes, "local")
	release()
	var finish func()
	select {
	case finish = <-foreground:
	case done := <-utility:
		done()
		t.Fatal("utility overtook queued foreground")
	case <-t.Context().Done():
		t.Fatal("foreground was not admitted")
	}
	t.Cleanup(finish)
	select {
	case done := <-utility:
		done()
		t.Fatal("utility overlapped foreground")
	default:
	}
	finish()
	select {
	case done := <-utility:
		done()
	case <-t.Context().Done():
		t.Fatal("utility did not resume")
	}
}

func TestAdmissionCancellationReleasesForegroundPriority(t *testing.T) {
	lanes := newUtilityLanes()
	_, release, err := lanes.acquire(t.Context(), "local", true, UtilityClassQuality)
	testutil.FailErr(t, "hold utility", err)
	t.Cleanup(release)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := lanes.acquireForeground(ctx, "local", true); result <- err }()
	awaitForegroundWaiter(t, lanes, "local")
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel = %v", err)
	}
	release()
	_, done, err := lanes.acquire(t.Context(), "local", true, UtilityClassQuality)
	testutil.FailErr(t, "utility after canceled foreground", err)
	done()
}

func TestAdmissionRejectsCanceledContextBeforeTakingLane(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	lanes := newUtilityLanes()
	_, _, err := lanes.acquire(ctx, "local", true, UtilityClassOverlay)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled overlay = %v", err)
	}
	done, err := lanes.acquireForeground(t.Context(), "local", true)
	testutil.FailErr(t, "foreground after cancellation", err)
	done()
	done()
	_, done, err = lanes.acquire(t.Context(), "local", true, UtilityClassRequested)
	testutil.FailErr(t, "utility after repeated release", err)
	done()
}

func TestAdmissionIsolationAndOptionalPlane(t *testing.T) {
	var lanes *utilityLanes
	done, err := lanes.acquireForeground(t.Context(), "local", true)
	testutil.FailErr(t, "absent lane", err)
	done()
	var plane *UtilityPlane
	done, err = plane.acquireForeground(t.Context(), nil)
	testutil.FailErr(t, "absent plane", err)
	done()
	lanes = newUtilityLanes()
	done, err = lanes.acquireForeground(t.Context(), "local-a", true)
	testutil.FailErr(t, "first provider", err)
	defer done()
	_, other, err := lanes.acquire(t.Context(), "local-b", true, UtilityClassQuality)
	testutil.FailErr(t, "independent provider", err)
	other()
}

func TestBackgroundSynthesisWaitsForLocalForegroundIdle(t *testing.T) {
	lanes := newUtilityLanes()
	foreground, err := lanes.acquireForeground(t.Context(), "local", true)
	testutil.FailErr(t, "admit foreground", err)
	foreground()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	_, _, err = lanes.acquire(ctx, "local", true, UtilityClassBackground)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("background bypassed idle wait: %v", err)
	}
	_, release, err := lanes.acquire(t.Context(), "hosted", false, UtilityClassBackground)
	testutil.FailErr(t, "hosted background", err)
	release()
}

func TestBackgroundSynthesisDoesNotPublishTurnErrors(t *testing.T) {
	life := &recordingLifecycle{}
	sum := &RegistrySummarizer{Class: UtilityClassBackground, Lifecycle: life}
	id, occupied := sum.beginLaneCall(occupiedSessionCtx(), "synthesis", "local", "model")
	failure := errors.New("isolated synthesis failure")
	sum.endLaneCall(occupiedSessionCtx(), occupied, id, "local", "model", &failure)
	if occupied || len(life.evs) != 0 {
		t.Fatal("background synthesis changed foreground activity")
	}
}

// A title waiting for post-coordinator idle cannot own the next available slot.
func TestDelayedUtilityYieldsToEligibleWaiters(t *testing.T) {
	for _, class := range []UtilityClass{UtilityClassRequested, UtilityClassOverlay} {
		t.Run(string(class), func(t *testing.T) {
			lanes := newUtilityLanes()
			done, err := lanes.acquireForeground(t.Context(), "local", true)
			testutil.FailErr(t, "complete coordinator turn", err)
			done()
			title, cancel := context.WithCancel(t.Context())
			defer cancel()
			ended := make(chan error, 1)
			go func() {
				_, release, err := lanes.acquire(title, "local", true, UtilityClassBackground)
				if release != nil {
					release()
				}
				ended <- err
			}()
			testutil.WaitFor(t, "title queued during idle window", func() bool {
				lanes.mu.Lock()
				defer lanes.mu.Unlock()
				return len(lanes.lanes["local"].backgroundQueue) == 1
			})
			ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
			defer stop()
			_, release, err := lanes.acquire(ctx, "local", true, class)
			testutil.FailErr(t, "admit eligible work before idle deadline", err)
			release()
			cancel()
			if err := <-ended; !errors.Is(err, context.Canceled) {
				t.Fatalf("title ended with %v", err)
			}
		})
	}
}
