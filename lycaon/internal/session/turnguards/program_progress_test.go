package turnguards

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type programSessions map[string]*api.Session

func (s programSessions) Get(_ context.Context, id string) (*api.Session, error) { return s[id], nil }

func TestProgramProgressUsesLiveRootStoreAndWorkerFacts(t *testing.T) {
	store := programSessions{"parent": {ID: "parent"}, "child": {ID: "child", ParentSessionID: "parent"}}
	owner := progresstest.New(t, "parent", "child")
	progresstest.SeedRows(t, owner, "parent", progress.RowSpec{Label: "Root task"})
	progresstest.SeedRows(t, owner, "child", progress.RowSpec{Label: "Child-only task"})
	svc := &Service{store: store, progress: owner}
	state, err := svc.ProgramProgressState(t.Context(), "child")
	testutil.FailErr(t, "read actual root facts", err)
	if state.SessionID != "child" || state.RootSessionID != "parent" || state.Missing || state.OpenSteps != 1 || !state.WorkerChild || state.ReviewLoopActive {
		t.Fatalf("incorrect root/session facts: %+v", state)
	}
	progresstest.UpdateRows(t, owner, "parent", progress.UpdateRowSpec{ID: "p1", State: progresstest.State(progress.ProgressStateDone)})
	state, err = svc.ProgramProgressState(t.Context(), "parent")
	testutil.FailErr(t, "read current root facts", err)
	if state.Missing || state.OpenSteps != 0 || state.WorkerChild {
		t.Fatalf("stale or invented session facts: %+v", state)
	}
}

type unreadProgress struct{ err error }

func (p *unreadProgress) Snapshot(context.Context, string) (progress.Snapshot, error) {
	return progress.Snapshot{Rows: []progress.Row{{ID: "p1", State: progress.ProgressStatePending}}}, p.err
}

// Unread progress is neither a missing plan nor a plan without open steps.
func TestProgramProgressNeedsItsProgressRead(t *testing.T) {
	steps := &unreadProgress{err: errors.New("store cannot be read")}
	svc := &Service{store: programSessions{"session": {ID: "session"}}, progress: steps}
	var unread *noticeerr.UnreadError
	if state, err := svc.ProgramProgressState(t.Context(), "session"); !errors.Is(err, steps.err) || !errors.As(err, &unread) {
		t.Fatalf("unread progress answered %+v, %v", state, err)
	}
	steps.err = nil
	state, err := svc.ProgramProgressState(t.Context(), "session")
	testutil.FailErr(t, "read progress again", err)
	if state.Missing || state.OpenSteps != 1 {
		t.Fatalf("progress = %+v", state)
	}
}

func TestProgramProgressRejectsMissingIdentityAndCancellation(t *testing.T) {
	for _, svc := range []*Service{nil, {}, {store: programSessions{}}, {store: programSessions{"requested": {ID: "other"}}}} {
		if _, err := svc.ProgramProgressState(t.Context(), "requested"); err == nil {
			t.Fatal("missing or mismatched session facts admitted")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (&Service{}).ProgramProgressState(ctx, "session"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
}

type readOnlyProgramProgress struct{}

func (readOnlyProgramProgress) Snapshot(context.Context, string) (progress.Snapshot, error) {
	return progress.Snapshot{}, nil
}

func TestProgramProgressExposesOnlyInstalledMutationDependencies(t *testing.T) {
	t.Parallel()

	for _, svc := range []*Service{nil, {}, {progress: readOnlyProgramProgress{}}} {
		if svc.ProgramProgressStore() != nil || svc.ProgramProgressReconciler() != nil {
			t.Fatal("command envelope was given a missing or read-only mutation dependency")
		}
	}

	store := progresstest.New(t, "session")
	reconciler := progressclosure.New(workerrecords.New(testdbfixture.Open(t, "worker-progress.db")))
	svc := &Service{progress: store, ProgressClosure: reconciler}
	if svc.ProgramProgressStore() != store || svc.ProgramProgressReconciler() != reconciler {
		t.Fatal("command envelope did not receive the installed mutation dependencies")
	}
}

func TestClassifyTurnAdoption_InconsistentProgressKindAndPayload(t *testing.T) {
	t.Parallel()

	intent := api.Message{ID: "u-1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Do work"}

	// Progress update kind without payload still classifies as adopted (kind-first).
	kindOnly := []api.Message{
		intent,
		{ID: "p-1", Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Kind: api.MessageKindProgressUpdate},
	}
	if got := classifyTurnAdoption(kindOnly, nil); got != turnAdoptionAdopted {
		t.Fatalf("kind-only progress update = %v, want turnAdoptionAdopted", got)
	}

	// ProgressUpdate payload on a non-progress-update kind must not classify as adopted.
	payloadOnly := []api.Message{
		intent,
		{
			ID:             "n-1",
			Role:           api.MessageRoleAssistant,
			Origin:         api.MessageOriginModel,
			Kind:           api.MessageKindAgentNote,
			ProgressUpdate: &api.ProgressUpdateMeta{},
		},
	}
	if got := classifyTurnAdoption(payloadOnly, nil); got != turnAdoptionNone {
		t.Fatalf("payload-only non-progress kind = %v, want turnAdoptionNone", got)
	}
}
