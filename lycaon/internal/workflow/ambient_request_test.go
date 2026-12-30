package workflow

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hostctx"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFollowUpRepairsPersistedWorkflowGap(t *testing.T) {
	mgr, sessions, _, _ := testManagerWithRegistry(t)
	original, err := mgr.Ambient.StartAmbient(t.Context(), "sess-1", "implement", "1.0.0")
	testutil.FailErr(t, "start original workflow", err)
	original.Status = api.WorkflowRunStatusComplete
	completedAt := time.Now().UTC()
	original.CompletedAt = &completedAt
	testutil.FailErr(t, "persist completed workflow", runstatetest.Save(t.Context(), mgr.Store, original))
	// The new manager reads only persisted workflow state.
	recovered := NewManager(mgr.Store, sessions, mgr.Resolver.Overlay, nil)
	if !recovered.Requests.AcceptsEmptyRequest(t.Context(), "sess-1") {
		t.Fatal("empty follow-up should use the default request contract")
	}
	active, err := recovered.Store.Runs.ActiveBySession(t.Context(), "sess-1")
	testutil.FailErr(t, "read after preflight", err)
	if active != nil {
		t.Fatal("preflight created a workflow")
	}
	if !errors.Is(recovered.Policy.AssertSessionRunnable(t.Context(), "sess-1"), runstate.ErrNoActiveRun) {
		t.Fatal("unbound coordinator execution must be rejected")
	}
	_, response, handled, err := recovered.Requests.PrepareUserRequest(t.Context(), "sess-1", "")
	testutil.FailErr(t, "prepare empty follow-up", err)
	if !handled || response == nil {
		t.Fatal("empty follow-up must open the default workflow question")
	}
	active, err = recovered.Store.Runs.ActiveBySession(t.Context(), "sess-1")
	testutil.FailErr(t, "read recovered workflow", err)
	if active == nil || active.ID == original.ID || !runstate.IsAmbientRun(active) {
		t.Fatalf("recovered workflow = %+v", active)
	}
	old, err := recovered.Store.Runs.Get(t.Context(), original.ID)
	testutil.FailErr(t, "read original history", err)
	if old.Status != api.WorkflowRunStatusComplete {
		t.Fatal("follow-up rewrote completed history")
	}
}

func TestEnsureSessionWorkflowConcurrentRequestsShareRun(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	const count = 8
	runs := make([]*api.WorkflowRun, count)
	errs := make([]error, count)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range count {
		wg.Go(func() {
			<-start
			runs[i], errs[i] = mgr.Ambient.EnsureSessionWorkflow(t.Context(), "sess-1")
		})
	}
	close(start)
	wg.Wait()
	for i := range count {
		testutil.FailErr(t, "ensure concurrent workflow", errs[i])
		if runs[i] == nil || runs[0] == nil || runs[i].ID != runs[0].ID {
			t.Fatalf("concurrent requests selected different runs: %+v", runs)
		}
	}
}

type workflowSessionReadStub struct {
	sessionstore.SessionRepository
	err error
}

func (s workflowSessionReadStub) Get(context.Context, string) (*api.Session, error) {
	return nil, s.err
}

func (s workflowSessionReadStub) ResolveEffectiveMode(context.Context, string) (sessionstore.RootAuthority, error) {
	return sessionstore.RootAuthority{}, s.err
}

func TestEnsureSessionWorkflowWorkersAndReadFailures(t *testing.T) {
	mgr, sessions, _, _ := testManager(t)
	parent, err := sessions.Sessions.Get(t.Context(), "sess-1")
	testutil.FailErr(t, "read parent session", err)
	worker, err := sessions.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "repo-researcher"})
	testutil.FailErr(t, "create worker session", err)
	run, err := mgr.Ambient.EnsureSessionWorkflow(t.Context(), worker.ID)
	testutil.FailErr(t, "worker execution scope", err)
	if run != nil {
		t.Fatal("worker received an independent ambient workflow")
	}
	testutil.FailErr(t, "worker runnable without ambient", mgr.Policy.AssertSessionRunnable(t.Context(), worker.ID))
	failure := errors.New("session read failed")
	failedSessions := workflowSessionReadStub{SessionRepository: sessions.Sessions, err: failure}
	mgr.Policy.Sessions = failedSessions
	mgr.Ambient.Sessions = failedSessions
	mgr.Requests.SessionStore = failedSessions
	_, _, _, err = mgr.Requests.PrepareUserRequest(t.Context(), "sess-1", "follow up")
	if !errors.Is(err, failure) {
		t.Fatalf("prepare error = %v, want session read failure", err)
	}
	if mgr.Requests.AcceptsEmptyRequest(t.Context(), "sess-1") {
		t.Fatal("failed request preflight must deny")
	}
}

func TestAmbientAttachmentNeverReplacesActiveCatalogRun(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	run, err := startRun(t.Context(), mgr, "sess-1", "plan", "1.0.1")
	testutil.FailErr(t, "start catalog workflow", err)
	_, err = mgr.Ambient.StartAmbient(hostctx.WithHumanWorkflowStart(t.Context()), run.SessionID, "implement", "1.0.0")
	if !errors.Is(err, runstate.ErrActiveRunExists) {
		t.Fatalf("ambient attachment = %v, want active conflict", err)
	}
	active, err := mgr.Ambient.EnsureSessionWorkflow(t.Context(), run.SessionID)
	testutil.FailErr(t, "retain active catalog run", err)
	if active == nil || active.ID != run.ID {
		t.Fatalf("active catalog run replaced: %+v", active)
	}
}

func TestWorkflowRepairRespectsSessionStopAdmission(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	mgr.Starts.Barrier = rejectingSessionAdmission{}
	_, _, _, err := mgr.Requests.PrepareUserRequest(t.Context(), "sess-1", "follow up")
	if !errors.Is(err, lifecycle.ErrStopping) {
		t.Fatalf("prepare = %v, want stop admission rejection", err)
	}
	run, err := mgr.Store.Runs.ActiveBySession(t.Context(), "sess-1")
	testutil.FailErr(t, "read after rejected repair", err)
	if run != nil {
		t.Fatalf("rejected repair attached a workflow: %+v", run)
	}
}

type rejectingSessionAdmission struct{}

func (rejectingSessionAdmission) WithSessionTreeAdmission(context.Context, string, func() error) error {
	return lifecycle.ErrStopping
}

// A run whose stored definition cannot be used counts as stopped: the chat
// names it, and the next message is written under a run that works.
func TestAChatWithAnUnusableRunStillTakesMessages(t *testing.T) {
	type chat struct {
		mgr      *RunManager
		sessions *sessionstore.Repositories
	}
	ambient := func(t *testing.T, c chat) *api.WorkflowRun {
		run, err := c.mgr.Ambient.EnsureSessionWorkflow(t.Context(), "sess-1")
		testutil.FailErr(t, "start ambient run", err)
		return run
	}
	catalog := func(t *testing.T, c chat) *api.WorkflowRun {
		run, err := startRun(t.Context(), c.mgr, "sess-1", "plan", "1.0.1")
		testutil.FailErr(t, "start catalog run", err)
		return run
	}
	paused := func(t *testing.T, c chat) *api.WorkflowRun {
		run, err := c.mgr.Controls.Pause(t.Context(), catalog(t, c).ID, "hold")
		testutil.FailErr(t, "pause catalog run", err)
		return run
	}
	other, err := workflowdef.EncodeRunManifest(workflowdef.Manifest{ID: "other", Version: "9.0.0"})
	testutil.FailErr(t, "encode another workflow", err)
	for runName, start := range map[string]func(*testing.T, chat) *api.WorkflowRun{"ambient": ambient, "catalog": catalog, "paused": paused} {
		for definitionName, stored := range map[string]string{"undecodable": "{", "another workflow": other} {
			t.Run(runName+"/"+definitionName, func(t *testing.T) {
				mgr, sessions, _, _ := testManagerWithRegistry(t)
				broken := start(t, chat{mgr, sessions})
				_, err := sessions.DB().ExecContext(t.Context(), "UPDATE workflow_run_manifests SET manifest_yaml = ? WHERE run_id = ?", stored, broken.ID)
				testutil.FailErr(t, "damage stored definition", err)

				if _, err := mgr.Resolver.ForRun(t.Context(), broken); !runstate.RunCannotContinue(err) {
					t.Fatalf("definition error = %v, want a run that cannot continue", err)
				}
				_, _, _, err = mgr.Requests.PrepareUserRequest(t.Context(), "sess-1", "carry on")
				testutil.FailErr(t, "write in the chat", err)
				testutil.FailErr(t, "run the chat's turn", mgr.Policy.AssertSessionRunnable(t.Context(), "sess-1"))

				ended, err := mgr.Store.Runs.Get(t.Context(), broken.ID)
				testutil.FailErr(t, "read ended run", err)
				if ended.Status != api.WorkflowRunStatusCanceled {
					t.Fatalf("unusable run status = %q", ended.Status)
				}
				active, err := mgr.Store.Runs.ActiveBySession(t.Context(), "sess-1")
				testutil.FailErr(t, "read active run", err)
				if active == nil || active.ID == broken.ID || !runstate.IsAmbientRun(active) {
					t.Fatalf("active run = %+v, want a new ambient run", active)
				}
			})
		}
	}
}

// Nobody chose the ambient run, so one its workflow does not describe makes way.
func TestAnAmbientRunInAMissingPhaseMakesWay(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	stray, err := mgr.Ambient.EnsureSessionWorkflow(t.Context(), "sess-1")
	testutil.FailErr(t, "start ambient run", err)
	stray.CurrentPhase = "gone"
	testutil.FailErr(t, "put the run into another phase", mgr.Store.Commands.CommitCommand(t.Context(), stray, runstate.CommandMutation{OperationID: "set-gone-phase", Kind: "test", InputDigest: "gone"}))
	next, err := mgr.Ambient.EnsureSessionWorkflow(t.Context(), "sess-1")
	testutil.FailErr(t, "write in the chat", err)
	testutil.FailErr(t, "run the chat's turn", mgr.Policy.AssertSessionRunnable(t.Context(), "sess-1"))
	if next.ID == stray.ID || !runstate.IsAmbientRun(next) {
		t.Fatalf("active run = %+v, want a new ambient run", next)
	}
}
