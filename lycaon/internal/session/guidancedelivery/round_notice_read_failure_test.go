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

func (r *toggleJobReader) ParentGeneration(context.Context, string) (int64, error) {
	if r.err != nil {
		return 0, r.err
	}
	return 1, nil
}

func TestFailedReadAtTurnOpeningPreservesRoundAndFinishedNotices(t *testing.T) {
	for _, tc := range []struct {
		name  string
		order []anchor.ID
		ended bool
	}{
		{"quiet alone", []anchor.ID{anchor.WorkerRoundNotice}, false},
		{"round ended", []anchor.ID{anchor.WorkerRoundNotice}, true},
		{"quiet first", []anchor.ID{anchor.WorkerRoundNotice, anchor.WorkerTaskFinished}, false},
		{"completion first", []anchor.ID{anchor.WorkerTaskFinished, anchor.WorkerRoundNotice}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkNoticesAcrossReadFailure(t, tc.order, tc.ended)
		})
	}
}

func checkNoticesAcrossReadFailure(t *testing.T, order []anchor.ID, ended bool) {
	t.Helper()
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
			doneJob:  {ID: doneJob, Status: api.WorkerStatusComplete, Attempt: 1},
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

	quietFacts := kick.WorkerRoundNoticeFacts{
		JobID:     quietJob,
		Worker:    "scout",
		AgentType: "explorer",
		Kind:      kick.RoundNoticeQuiet,
	}
	var wantIDs, wantSignals []string
	for _, notice := range order {
		if notice == anchor.WorkerRoundNotice {
			svc.Emit(ctx, sessionID, notice, anchor.Envelope{Subject: quietJob, WorkerRoundNotice: &quietFacts})
		} else {
			svc.Emit(ctx, sessionID, notice, results.EnvelopeForTerminal(ctx, sessionID, doneJob))
		}
		wantIDs = append(wantIDs, anchor.InformRender(notice))
		wantSignals = append(wantSignals, notice.String())
	}

	if got := svc.PendingIDs(ctx, sessionID); !slices.Equal(got, wantIDs) {
		t.Fatalf("PendingIDs on failed read = %v, want %v", got, wantIDs)
	}
	if err := svc.DeliverPending(ctx, sessionID); !errors.Is(err, readErr) {
		t.Fatalf("DeliverPending on failed read err = %v, want %v", err, readErr)
	}
	if len(delivered) != 0 {
		t.Fatalf("delivered %d messages during failed read, want 0", len(delivered))
	}

	jobs.err = nil
	if ended {
		jobs.tasks[quietJob].Status = api.WorkerStatusComplete
		wantIDs, wantSignals = nil, nil
	}
	if got := svc.PendingIDs(ctx, sessionID); !slices.Equal(got, wantIDs) {
		t.Fatalf("PendingIDs after read recovery = %v, want %v", got, wantIDs)
	}
	testutil.FailErr(t, "DeliverPending after recovery", svc.DeliverPending(ctx, sessionID))
	var gotSignals []string
	for _, message := range delivered {
		gotSignals = append(gotSignals, message.HostSignalID)
	}
	if !slices.Equal(gotSignals, wantSignals) {
		t.Fatalf("delivered signals = %v, want %v", gotSignals, wantSignals)
	}

	// A subsequent turn delivers neither notice again.
	if got := svc.PendingIDs(ctx, sessionID); len(got) != 0 {
		t.Fatalf("PendingIDs after delivery = %v, want empty", got)
	}
	testutil.FailErr(t, "DeliverPending second pass", svc.DeliverPending(ctx, sessionID))
	if len(delivered) != len(wantSignals) {
		t.Fatalf("delivered %d messages after second pass, want %d", len(delivered), len(wantSignals))
	}
}
