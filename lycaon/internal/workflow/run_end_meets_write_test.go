package workflow

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/lifecycle"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// writtenRuns lets another write to a run come right after each of the first
// reads. Not every writer takes the lock of the run's variables: moving a
// blueprint advances the run without it. So a write also comes between while the
// end of the run holds that lock.
type writtenRuns struct {
	lifecycle.RunReader
	t     *testing.T
	vars  *runstate.Variables
	reads int
}

func (r *writtenRuns) Get(ctx context.Context, runID string) (*api.WorkflowRun, error) {
	run, err := r.RunReader.Get(ctx, runID)
	r.write(run)
	return run, err
}

func (r *writtenRuns) ActiveBySession(ctx context.Context, sessionID string) (*api.WorkflowRun, error) {
	run, err := r.RunReader.ActiveBySession(ctx, sessionID)
	r.write(run)
	return run, err
}

func (r *writtenRuns) write(read *api.WorkflowRun) {
	r.t.Helper()
	if r.reads == 0 || read == nil || read.Status.IsTerminal() {
		return
	}
	r.reads--
	written, err := r.vars.StampLocked(r.t.Context(), read.ID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		return runstate.SetHostVar(vars, "written_between", r.reads), true, nil
	})
	testutil.FailErr(r.t, "write between", err)
	if written.Revision == read.Revision {
		r.t.Fatalf("the write left the run at revision %d", read.Revision)
	}
}

// Whatever ends a run for the person ends it also when a worker writes to the
// run at that moment.
func TestAWriteToTheRunDoesNotKeepItFromEnding(t *testing.T) {
	const writes = 6
	for name, end := range map[string]func(*testing.T, *RunManager, *api.WorkflowRun) error{
		"the session stops": func(t *testing.T, mgr *RunManager, run *api.WorkflowRun) error {
			return mgr.Controls.StopSession(t.Context(), run.SessionID, "user stopped")
		},
		"the person leaves the workflow": func(t *testing.T, mgr *RunManager, run *api.WorkflowRun) error {
			_, _, err := mgr.Slash.TrySlashPrompt(t.Context(), run.SessionID, "/exit", uuid.NewString())
			return err
		},
		"the person writes in a chat whose run is unusable": func(t *testing.T, mgr *RunManager, run *api.WorkflowRun) error {
			_, _, _, err := mgr.Requests.PrepareUserRequest(t.Context(), run.SessionID, "carry on")
			return err
		},
		"the person starts another workflow": func(t *testing.T, mgr *RunManager, run *api.WorkflowRun) error {
			_, err := mgr.Starts.StartHuman(t.Context(), run.SessionID, api.StartWorkflowRunRequest{WorkflowID: "options", WorkflowVersion: "1.0.1"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			mgr, sessions, _, _ := testManagerWithRegistry(t)
			run, err := startRun(t.Context(), mgr, "sess-1", "plan", "1.0.1")
			testutil.FailErr(t, "start the run", err)
			if name == "the person writes in a chat whose run is unusable" {
				_, err := sessions.DB().ExecContext(t.Context(), "UPDATE workflow_run_manifests SET manifest_yaml = '{' WHERE run_id = ?", run.ID)
				testutil.FailErr(t, "damage the stored definition", err)
			}
			between := &writtenRuns{RunReader: mgr.Store.Runs, t: t, vars: mgr.Vars, reads: writes}
			mgr.Controls.Runs, mgr.Starts.Runs = between, between

			testutil.FailErr(t, "end the run", end(t, mgr, run))
			if between.reads == writes {
				t.Fatal("no write came between")
			}
			ended, err := mgr.Store.Runs.Get(t.Context(), run.ID)
			testutil.FailErr(t, "read the run", err)
			if ended.Status != api.WorkflowRunStatusCanceled {
				t.Fatalf("status = %q, want canceled", ended.Status)
			}
		})
	}
}

// A run that another request ended is left as it is.
func TestExitOfARunThatEndedMeanwhileKeepsItsEnd(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	run, err := startRun(t.Context(), mgr, "sess-1", "plan", "1.0.1")
	testutil.FailErr(t, "start the run", err)
	ended, err := mgr.Controls.Fail(t.Context(), run.ID, api.WorkflowFailure{Code: "broken", Message: "it broke"})
	testutil.FailErr(t, "fail the run", err)

	exited, err := mgr.Controls.ExitCurrent(t.Context(), run.SessionID, run.ID, "user_exit")
	testutil.FailErr(t, "exit the ended run", err)
	if exited.Status != api.WorkflowRunStatusFailed || exited.Revision != ended.Revision {
		t.Fatalf("exited run = %q at revision %d, want failed at %d", exited.Status, exited.Revision, ended.Revision)
	}
}
