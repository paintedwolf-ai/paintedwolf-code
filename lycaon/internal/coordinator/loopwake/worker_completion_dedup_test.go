package loopwake

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type guidanceCapture struct {
	prompts.PromptTemplateEngine
	digest   string
	decision bool
}

func (c *guidanceCapture) RenderKick(_ context.Context, _ prompts.Reader, id string, data map[string]any) (string, error) {
	c.digest, _ = data["worker_digest"].(string)
	_, c.decision = data["last_worker_decision_request"]
	// Like the catalog template, emit the part boundary when the kick asks for it.
	boundary, _ := data["split_parts"].(string)
	return id + boundary + c.digest, nil
}

type guidanceFixture struct {
	*queuedWaitFixture
	kicks    kick.KickEngine
	registry *anchor.Registry
	capture  guidanceCapture
	reader   prompts.Reader
	settled  atomic.Bool
}

func newGuidanceFixture(t *testing.T) *guidanceFixture {
	t.Helper()
	registry, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load guidance", err)
	f := &guidanceFixture{queuedWaitFixture: newQueuedWaitFixture(t), registry: registry, reader: declaredRequestReader(t)}
	f.kicks.SetPromptEngine(&f.capture)
	bus := anchor.NewBus(&f.kicks)
	bus.SetSessions(testutil.ChatSession)
	bus.SetRegistry(registry)
	f.deps.QueueInform = bus.Emit
	f.deps.ParentWorkerReading = idleParentReading
	f.deps.ObserveCompletion = observeOwed(func(context.Context, string, string) (bool, error) {
		return (workeroutcomes.ResultFacts{Acknowledged: f.settled.Load()}).Owed(), nil
	})
	f.loop.SetDeps(f.deps)
	finish := f.loop.Admission.BeginPromptExecution(t.Context(), "session")
	t.Cleanup(func() { f.drain(t, finish) })
	return f
}

func (f *guidanceFixture) notify(ctx context.Context, job string, env anchor.Envelope) {
	f.loop.Nudges.NudgeAfterWorkerJobTerminal(ctx, "session", job, anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", env)
}

func (f *guidanceFixture) stageWorker(t *testing.T) (string, uint64) {
	t.Helper()
	id := f.kicks.TakePendingKickIDUnless("session", nil)
	if id == "" || id != f.registry.InformRender(anchor.WorkerTaskFinished) {
		t.Fatalf("staged guidance = %q", id)
	}
	subject := f.kicks.StagedSubject("session")
	_, lease, ok, err := f.kicks.RenderPendingNudge(t.Context(), "session", kick.CoordinatorKickRenderContext{Reader: f.reader})
	if !ok || err != nil || lease == 0 {
		t.Fatalf("stage %q lease %d, ok=%v err=%v", subject, lease, ok, err)
	}
	return subject, lease
}

func TestSameResultVsDistinctResultDeliveryBoundary(t *testing.T) {
	f := newGuidanceFixture(t)
	ctx := t.Context()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, job := range []string{"first", "second"} {
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				f.notify(ctx, job, anchor.Envelope{WorkerAttempt: 1, WorkerDigest: job})
			}()
		}
	}
	close(start)
	wg.Wait()
	var delivered []string
	for range 2 {
		job, lease := f.stageWorker(t)
		f.notify(ctx, job, anchor.Envelope{WorkerAttempt: 1, WorkerDigest: job})
		if f.capture.digest != job || f.kicks.AckPendingNudge("session", lease) != job {
			t.Fatalf("lost subject %q, digest=%q", job, f.capture.digest)
		}
		delivered = append(delivered, job)
	}
	slices.Sort(delivered)
	if !slices.Equal(delivered, []string{"first", "second"}) || len(f.kicks.PendingKickIDsUnless("session", nil)) != 0 {
		t.Fatalf("delivered %v, pending %v", delivered, f.kicks.PendingKickIDsUnless("session", nil))
	}
}

func TestWorkerGuidanceAcrossDecisionResumption(t *testing.T) {
	for _, stage := range []string{"queued", "rendered", "acknowledged"} {
		t.Run(stage, func(t *testing.T) {
			f := newGuidanceFixture(t)
			ctx := t.Context()
			decision := anchor.Envelope{WorkerAttempt: 1, WorkerDigest: "held"}
			decision.WithWorkerDecision(api.WorkerDecisionRequest{WorkerID: "job", Question: "Which output?"}, "worker")
			f.notify(ctx, "job", decision)
			f.notify(ctx, "job", anchor.Envelope{})
			var prior uint64
			if stage != "queued" {
				_, prior = f.stageWorker(t)
				if !f.capture.decision || f.capture.digest != "held" {
					t.Fatal("recovery erased the pending decision")
				}
				if stage == "acknowledged" && f.kicks.AckPendingNudge("session", prior) != "job" {
					t.Fatal("decision acknowledgment failed")
				}
			}
			result := anchor.Envelope{WorkerAttempt: 2, WorkerDigest: "complete"}
			f.notify(ctx, "job", result)
			f.notify(ctx, "job", decision)
			f.notify(ctx, "job", anchor.Envelope{})
			if stage == "rendered" && f.kicks.AckPendingNudge("session", prior) != "job" {
				t.Fatal("terminal guidance invalidated a rendered lease")
			}
			job, lease := f.stageWorker(t)
			if job != "job" || f.capture.decision || f.capture.digest != "complete" || lease == prior {
				t.Fatalf("successor %q lease %d digest %q decision %v", job, lease, f.capture.digest, f.capture.decision)
			}
			if f.kicks.AckPendingNudge("session", prior) != "" || f.kicks.AckPendingNudge("session", lease) != "job" {
				t.Fatal("prior lease consumed the successor")
			}
			f.settled.Store(true)
			f.notify(ctx, "job", result)
			f.notify(ctx, "job", anchor.Envelope{})
			if ids := f.kicks.PendingKickIDsUnless("session", nil); len(ids) > 0 {
				t.Fatalf("settled job delivered again: %v", ids)
			}
		})
	}
}

func TestPhaseWakePreservesDistinctGuidance(t *testing.T) {
	f := newGuidanceFixture(t)
	for _, inform := range []anchor.ID{anchor.FeedbackReceived, anchor.GateBlocked, anchor.FeedbackReceived} {
		f.loop.Nudges.Nudge(t.Context(), "session", anchor.PhaseAdvanced, inform, "", anchor.Envelope{})
	}
	want := []string{f.registry.InformRender(anchor.FeedbackReceived), f.registry.InformRender(anchor.GateBlocked)}
	if ids := f.kicks.PendingKickIDsUnless("session", nil); !slices.Equal(ids, want) {
		t.Fatalf("phase guidance %v want %v", ids, want)
	}
}
