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

type toggleJobReader struct {
	tasks map[string]*api.WorkerTask
	err   error
}

func (r *toggleJobReader) Get(id string) (*api.WorkerTask, bool) {
	if r.err != nil {
		return nil, false
	}
	t, ok := r.tasks[id]
	return t, ok
}

func (r *toggleJobReader) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	if r.err != nil {
		return nil, false, r.err
	}
	t, ok := r.tasks[id]
	return t, ok, nil
}

// One failed read at the opening of a turn, then a good read: both the quiet-worker
// round notice and the finished-result notice stay queued and are delivered once each.
func TestFailedReadAtTurnOpeningPreservesRoundAndFinishedNotices(t *testing.T) {
	const (
		sessionID = "coord-session"
		quietJob  = "job-quiet"
		doneJob   = "job-done"
	)
	ctx := t.Context()
	readErr := errors.New("worker job read failed")

	jobs := &toggleJobReader{
		tasks: map[string]*api.WorkerTask{
			quietJob: {ID: quietJob, Status: api.WorkerStatusRunning},
			doneJob:  {ID: doneJob, Status: api.WorkerStatusCompleted, Attempt: 1},
		},
		err: readErr,
	}
	results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{
		Tasks:   jobs,
		Digests: workeroutcomes.NewDigests(),
	})
	results.SetResultFacts(func(_ context.Context, jobID string) (string, bool, bool, error) {
		if jobs.err != nil {
			return "", false, false, jobs.err
		}
		if jobID == doneJob {
			return "pending", false, true, nil
		}
		return "", false, false, nil
	})
	results.SetResultNotices(func(_ context.Context, jobID string) (map[string]any, int, error) {
		if jobs.err != nil {
			return nil, 0, jobs.err
		}
		if jobID != doneJob {
			return nil, 0, nil
		}
		return map[string]any{
			"worker":        "builder",
			"leg_status":    "complete",
			"result_handle": "result-1",
			"disposition":   "pending",
			"acknowledged":  false,
			"changed":       []string{"app.go"},
			"not_applied":   []string(nil),
		}, 1, nil
	})

	reader := br07CoordinatorReader(t)
	capture := &capturingKickEngine{inner: prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testpath.ModuleRoot()})}
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(capture)

	var delivered []api.Message
	transcript := guidanceAppend(func(_ context.Context, _ string, messages ...api.Message) error {
		delivered = append(delivered, messages...)
		return nil
	})
	svc := New(
		br07StubSessions{sess: &api.Session{ID: sessionID, ProjectID: "proj-1"}},
		br07StubTranscriptStore{},
		transcript,
		&mutableCycleState{},
		results,
		nil,
	)
	svc.SetRequestReader(func(context.Context, *api.Session, []api.Message) (prompts.Reader, error) {
		return reader, nil
	})
	svc.Bind(kicks, anchor.NewBus(kicks))
	testutil.FailErr(t, "install anchor registry", svc.InstallAnchorRegistry())

	// Queue both the finished-result notice and the quiet-worker round notice.
	svc.Emit(ctx, sessionID, anchor.WorkerTaskFinished, results.EnvelopeForTerminal(ctx, sessionID, doneJob))
	quietFacts := kick.WorkerRoundNoticeFacts{
		JobID:     quietJob,
		Worker:    "scout",
		AgentType: "explorer",
		Kind:      kick.RoundNoticeQuiet,
	}
	svc.Emit(ctx, sessionID, anchor.WorkerRoundNotice, anchor.Envelope{
		Subject:           quietJob,
		WorkerRoundNotice: &quietFacts,
	})

	wantIDs := []string{
		anchor.InformRender(anchor.WorkerTaskFinished),
		anchor.InformRender(anchor.WorkerRoundNotice),
	}

	// Turn 1 opening with a failed read: prune must keep both notices, and staging must not drop them.
	if got := svc.PendingIDs(ctx, sessionID); !slices.Equal(got, wantIDs) {
		t.Fatalf("PendingIDs on failed read = %v, want %v", got, wantIDs)
	}
	if err := svc.DeliverPending(ctx, sessionID); !errors.Is(err, readErr) {
		t.Fatalf("DeliverPending on failed read err = %v, want %v", err, readErr)
	}
	if len(delivered) != 0 {
		t.Fatalf("delivered %d messages during failed read, want 0", len(delivered))
	}

	// Turn 2 opening with a good read: both notices are still queued and delivered once each.
	jobs.err = nil
	if got := svc.PendingIDs(ctx, sessionID); !slices.Equal(got, wantIDs) {
		t.Fatalf("PendingIDs after read recovery = %v, want %v", got, wantIDs)
	}
	testutil.FailErr(t, "DeliverPending after recovery", svc.DeliverPending(ctx, sessionID))
	if len(delivered) != 2 {
		t.Fatalf("delivered %d messages after recovery, want 2", len(delivered))
	}
	gotSignals := []string{delivered[0].HostSignalID, delivered[1].HostSignalID}
	wantSignals := []string{anchor.WorkerTaskFinished.String(), anchor.WorkerRoundNotice.String()}
	if !slices.Equal(gotSignals, wantSignals) {
		t.Fatalf("delivered signals = %v, want %v", gotSignals, wantSignals)
	}

	// A subsequent turn delivers neither notice again.
	if got := svc.PendingIDs(ctx, sessionID); len(got) != 0 {
		t.Fatalf("PendingIDs after delivery = %v, want empty", got)
	}
	testutil.FailErr(t, "DeliverPending second pass", svc.DeliverPending(ctx, sessionID))
	if len(delivered) != 2 {
		t.Fatalf("delivered %d messages after second pass, want 2", len(delivered))
	}
}
