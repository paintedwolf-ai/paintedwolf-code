package guidancedelivery

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/pkg/api"
)

type guidanceAppend func(context.Context, string, ...api.Message) error

func (appendMessages guidanceAppend) Append(ctx context.Context, session string, messages ...api.Message) error {
	return appendMessages(ctx, session, messages...)
}

func (appendMessages guidanceAppend) AppendWorkerNotice(ctx context.Context, session string, message api.Message, _ api.WorkerResultRef) (api.Message, error) {
	if err := appendMessages(ctx, session, message); err != nil {
		return api.Message{}, err
	}
	return message, nil
}

type workerGeneration struct {
	generation int64
	changing   bool
}

func (g *workerGeneration) ParentGeneration(context.Context, string) (int64, error) {
	if g.changing {
		g.generation++
	}
	return g.generation, nil
}

func (*workerGeneration) Get(string) (*api.WorkerTask, bool) { return nil, false }
func (*workerGeneration) ReadTask(context.Context, string) (*api.WorkerTask, bool, error) {
	return nil, false, nil
}

func (*workerGeneration) ReadTask(context.Context, string) (*api.WorkerTask, bool, error) {
	return nil, false, nil
}

func TestWorkerGuidanceRetainsSuccessorAcrossAppendAndAck(t *testing.T) {
	const session, job = "session", "job"
	ctx := t.Context()
	reader := br07CoordinatorReader(t)
	capture := &capturingKickEngine{inner: prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testpath.ModuleRoot()})}
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(capture)
	decisions := &mutableDecisions{pending: true}
	digests := workeroutcomes.NewDigests()
	generation := &workerGeneration{changing: true}
	results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Tasks: generation, Digests: digests, Decisions: decisions})
	attempt := 1
	acknowledged := false
	results.SetResultNotices(func(context.Context, string) (*anchor.FinishedWorker, int, error) {
		if attempt == 0 {
			return nil, 0, nil
		}
		return &anchor.FinishedWorker{Worker: "builder", Disposition: "none", Acknowledged: acknowledged}, attempt, nil
	})
	envelope := func(digest string) anchor.Envelope {
		digests.Put(job, digest)
		env := results.EnvelopeForTerminal(ctx, session, job)
		env.WorkerAttempt = attempt
		if env.WorkerDigest != digest || digests.Take(job) != "" {
			t.Fatal("terminal proof was not consumed once")
		}
		return env
	}
	prior := envelope("held proof")
	recovery := anchor.Envelope{Subject: job}
	var svc *Service
	emit := func(env anchor.Envelope) { svc.Emit(ctx, session, anchor.WorkerTaskFinished, env) }
	var appended, admitted []string
	transcript := guidanceAppend(func(_ context.Context, _ string, messages ...api.Message) error {
		for _, msg := range messages {
			appended = append(appended, msg.ID)
			if len(appended) == 1 {
				decisions.pending = false
				attempt++
				generation.generation++
				emit(recovery)
				emit(envelope("terminal proof"))
				emit(prior)
				emit(recovery)
			}
		}
		return nil
	})
	svc = New(br07StubSessions{sess: &api.Session{ID: session, ProjectID: "project"}}, br07StubTranscriptStore{}, transcript, &mutableCycleState{}, results, nil)
	svc.SetRequestReader(func(context.Context, *api.Session, []api.Message) (prompts.Reader, error) { return reader, nil })
	svc.Bind(kicks, anchor.NewBus(kicks))
	testutil.FailErr(t, "install anchor registry", svc.InstallAnchorRegistry())
	svc.SetKickAdmittedObserver(func(_ context.Context, sid, id, subject, receipt string) {
		if sid != session || !anchor.SameInform(id, anchor.WorkerTaskFinished) || subject != job || receipt == "" {
			t.Fatalf("wrong acknowledgment %q %q %q %q", sid, id, subject, receipt)
		}
		admitted = append(admitted, receipt)
	})
	emit(recovery)
	emit(prior)
	emit(recovery)
	if err := svc.DeliverPending(ctx, session); !errors.Is(err, workeroutcomes.ErrTornWorkerRead) || len(appended) != 0 || len(svc.PendingIDs(ctx, session)) != 1 {
		t.Fatalf("unstable observation: err=%v appended=%v", err, appended)
	}
	generation.changing = false
	testutil.FailErr(t, "deliver after stabilization", svc.DeliverPending(ctx, session))
	if len(appended) != 2 || !slices.Equal(appended, admitted) || len(capture.captured) != 2 || len(svc.PendingIDs(ctx, session)) != 0 {
		t.Fatalf("appended=%v admitted=%v observations=%d", appended, admitted, len(capture.captured))
	}
	first, last := capture.captured[0], capture.captured[1]
	if first["worker_digest"] != "held proof" || first["last_worker_decision_request"] == nil || last["worker_digest"] != "terminal proof" || last["last_worker_decision_request"] != nil {
		t.Fatal("decision or terminal proof crossed claims")
	}
	for _, current := range []int{attempt, 0} {
		attempt = current
		emit(prior)
		count := len(appended)
		testutil.FailErr(t, "late decision", svc.DeliverPending(ctx, session))
		if len(appended) != count+1 || !slices.Equal(appended, admitted) {
			t.Fatal("lost outstanding completion")
		}
		data := capture.captured[count]
		if data["worker_digest"] != nil || data["last_worker_decision_request"] != nil || data["decision_pending"] == true {
			t.Fatal("replayed superseded decision")
		}
	}
	attempt = 2
	acknowledged = true
	emit(prior)
	testutil.FailErr(t, "settled duplicate", svc.DeliverPending(ctx, session))
	if len(appended) != 4 || len(svc.PendingIDs(ctx, session)) != 0 {
		t.Fatal("settled worker was delivered again")
	}
}
