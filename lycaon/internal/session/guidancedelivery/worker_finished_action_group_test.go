package guidancedelivery

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerFinishedActionGroupPreservesDistinctDispositionsInBothOrders(t *testing.T) {
	ordinary1 := workeroutcomes.CompletionObservation{
		Facts:  workeroutcomes.ResultFacts{Disposition: "none", DecisionPending: false},
		Notice: &anchor.FinishedWorker{Worker: "w1", ResultHandle: "r1"},
	}
	ordinary2 := workeroutcomes.CompletionObservation{
		Facts:  workeroutcomes.ResultFacts{Disposition: "none", DecisionPending: false},
		Notice: &anchor.FinishedWorker{Worker: "w2", ResultHandle: "r2"},
	}
	overlay := workeroutcomes.CompletionObservation{
		Facts:  workeroutcomes.ResultFacts{Disposition: string(workeroutcomes.OverlayPending), DecisionPending: false},
		Notice: &anchor.FinishedWorker{Worker: "w3", ResultHandle: "r3"},
	}
	decision := workeroutcomes.CompletionObservation{
		Facts:  workeroutcomes.ResultFacts{Disposition: "none", DecisionPending: true},
		Notice: &anchor.FinishedWorker{Worker: "w4", ResultHandle: "r4"},
	}

	runOrder := func(name string, seq []struct {
		label string
		rc    workeroutcomes.CompletionObservation
		want  bool // wantSuppress
	}) {
		t.Helper()
		seen := map[string]bool{}
		for _, item := range seq {
			group := workerFinishedActionGroup(item.rc)
			suppressed := group != "" && seen[group]
			if suppressed != item.want {
				t.Fatalf("%s/%s: suppressed=%v, want %v (group=%q)", name, item.label, suppressed, item.want, group)
			}
			if group != "" {
				seen[group] = true
			}
		}
	}

	// Order 1: ordinary -> ordinary -> overlay -> decision
	runOrder("ordinary-overlay-decision", []struct {
		label string
		rc    workeroutcomes.CompletionObservation
		want  bool
	}{
		{"ordinary1", ordinary1, false},
		{"ordinary2", ordinary2, true},
		{"overlay", overlay, false},
		{"decision", decision, false},
	})

	// Order 2: decision -> overlay -> ordinary -> ordinary
	runOrder("decision-overlay-ordinary", []struct {
		label string
		rc    workeroutcomes.CompletionObservation
		want  bool
	}{
		{"decision", decision, false},
		{"overlay", overlay, false},
		{"ordinary1", ordinary1, false},
		{"ordinary2", ordinary2, true},
	})

	// Two distinct unresolved decisions are never suppressed by each other.
	runOrder("two-decisions", []struct {
		label string
		rc    workeroutcomes.CompletionObservation
		want  bool
	}{
		{"decision1", decision, false},
		{"decision2", decision, false},
	})
}

type obsoleteFirstWorkerTranscript struct {
	obsoleteJob string
	appended    []string
}

func (o *obsoleteFirstWorkerTranscript) Append(_ context.Context, _ string, messages ...api.Message) error {
	for _, msg := range messages {
		o.appended = append(o.appended, msg.WorkerID)
	}
	return nil
}

func (o *obsoleteFirstWorkerTranscript) AppendWorkerNotice(_ context.Context, _ string, message api.Message, notice api.WorkerResultRef) (api.Message, error) {
	if notice.JobID == o.obsoleteJob {
		return api.Message{}, store.ErrWorkerNoticeObsolete
	}
	o.appended = append(o.appended, notice.JobID)
	return message, nil
}

func TestObsoleteWorkerNoticeDoesNotSuppressNextGroupInstruction(t *testing.T) {
	for _, tc := range []struct {
		name           string
		obsoleteJob    string
		wantAppended   int
		wantSuppressed bool
	}{
		{name: "first obsolete leaves next unsuppressed", obsoleteJob: "job-1", wantAppended: 1, wantSuppressed: false},
		{name: "first saved suppresses next in same group", obsoleteJob: "", wantAppended: 2, wantSuppressed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const session = "session-action-group"
			ctx := t.Context()
			reader := br07CoordinatorReader(t)
			capture := &capturingKickEngine{inner: prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testpath.ModuleRoot()})}
			kicks := &kick.KickEngine{}
			kicks.SetPromptEngine(capture)

			generation := &workerGeneration{generation: 1}
			results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{
				Tasks:     generation,
				Digests:   workeroutcomes.NewDigests(),
				Decisions: &mutableDecisions{},
			})
			results.SetResultNotices(func(_ context.Context, jobID string) (*anchor.FinishedWorker, int, error) {
				return &anchor.FinishedWorker{
					Worker:       jobID,
					Disposition:  "none",
					ResultHandle: "res-" + jobID,
				}, 1, nil
			})

			tr := &obsoleteFirstWorkerTranscript{obsoleteJob: tc.obsoleteJob}
			svc := New(br07StubSessions{sess: &api.Session{ID: session, ProjectID: "project"}}, br07StubTranscriptStore{}, tr, &mutableCycleState{}, results, nil)
			svc.SetRequestReader(func(context.Context, *api.Session, []api.Message) (prompts.Reader, error) { return reader, nil })
			svc.Bind(kicks, anchor.NewBus(kicks))
			testutil.FailErr(t, "install anchor registry", svc.InstallAnchorRegistry())

			svc.Emit(ctx, session, anchor.WorkerTaskFinished, anchor.Envelope{Subject: "job-1", WorkerAttempt: 1})
			svc.Emit(ctx, session, anchor.WorkerTaskFinished, anchor.Envelope{Subject: "job-2", WorkerAttempt: 1})
			testutil.FailErr(t, "deliver worker finished notices", svc.DeliverPending(ctx, session))

			if len(tr.appended) != tc.wantAppended {
				t.Fatalf("appended notices = %v (len %d), want len %d", tr.appended, len(tr.appended), tc.wantAppended)
			}
			if len(capture.captured) != 2 {
				t.Fatalf("captured render count = %d, want 2", len(capture.captured))
			}
			gotSuppressed, _ := capture.captured[1]["suppress_group_action"].(bool)
			if gotSuppressed != tc.wantSuppressed {
				t.Fatalf("second notice suppress_group_action = %v, want %v", gotSuppressed, tc.wantSuppressed)
			}
		})
	}
}
