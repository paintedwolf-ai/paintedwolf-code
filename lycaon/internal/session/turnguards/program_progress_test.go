package turnguards

import (
	"context"
	"database/sql"
	"errors"
	"testing"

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

type failingClosureAccounts struct{ err error }

func (f failingClosureAccounts) ListUnaccountedSucceededTx(context.Context, *sql.Tx, string) ([]workerrecords.UnaccountedSucceededResult, error) {
	return nil, f.err
}

func (f failingClosureAccounts) ResolveResultForAckTx(context.Context, *sql.Tx, workerrecords.Actor, string) (workerrecords.ResultRef, error) {
	return workerrecords.ResultRef{}, f.err
}

func (f failingClosureAccounts) AccountJobsTx(context.Context, *sql.Tx, []string) error {
	return f.err
}

func TestProgramProgressSkipsProgressClosureForWorkerChild(t *testing.T) {
	sessions := programSessions{
		"parent": {ID: "parent"},
		"child":  {ID: "child", ParentSessionID: "parent"},
	}
	owner := progresstest.New(t, "parent", "child")
	progresstest.SeedRows(t, owner, "parent", progress.RowSpec{Label: "Root task"})
	svc := &Service{
		store:           sessions,
		progress:        owner,
		ProgressClosure: progressclosure.New(failingClosureAccounts{err: errors.New("closure unavailable")}),
	}
	state, err := svc.ProgramProgressState(t.Context(), "child")
	testutil.FailErr(t, "worker child must skip progress closure read", err)
	if !state.WorkerChild || state.Reconciliation != nil {
		t.Fatalf("worker child state = %+v", state)
	}
	if _, err := svc.ProgramProgressState(t.Context(), "parent"); err == nil {
		t.Fatal("coordinator session must still propagate progress closure read error")
	}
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
