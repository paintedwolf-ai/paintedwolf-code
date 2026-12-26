package lifecycle_test

import (
	"cmp"
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/testutil"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	workflowlifecycle "github.com/lycaon/lycaon/internal/workflow/lifecycle"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

var errStoreUnread = errors.New("store cannot be read")

// unreadRuns fails the reads of the runs named in runs and vars.
type unreadRuns struct {
	workflowlifecycle.RunReader
	runs, vars string
	varsErr    error
}

func (r *unreadRuns) Get(ctx context.Context, id string) (*api.WorkflowRun, error) {
	if id == r.runs {
		return nil, errStoreUnread
	}
	return r.RunReader.Get(ctx, id)
}

func (r *unreadRuns) GetScaffoldVars(ctx context.Context, id string) (map[string]any, error) {
	if id == r.vars {
		return nil, cmp.Or(r.varsErr, errStoreUnread)
	}
	return r.RunReader.GetScaffoldVars(ctx, id)
}

// A workflow ends or is replaced with the posture it recorded. While that
// record cannot be read the run stays as it is, and the same act works later.
func TestAWorkflowEndsOnlyWithItsRecordedPosture(t *testing.T) {
	ctx := t.Context()
	for name, act := range map[string]func(*workflow.RunManager, *api.WorkflowRun) error{
		"exit": func(mgr *workflow.RunManager, run *api.WorkflowRun) error {
			_, err := mgr.Controls.Exit(ctx, run.SessionID, run.ID, run.Revision, "left")
			return err
		},
		"stop": func(mgr *workflow.RunManager, run *api.WorkflowRun) error {
			return mgr.Controls.StopSession(ctx, run.SessionID, "user stopped")
		},
		"replace": func(mgr *workflow.RunManager, run *api.WorkflowRun) error {
			_, err := startRun(ctx, mgr, run.SessionID, "options", "1.0.1")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			mgr, st, _, _ := testManagerWithRegistry(t)
			testutil.FailErr(t, "choose a posture", st.Sessions.UpdateSession(ctx, "sess-1", func(s *api.Session) {
				s.Posture = api.SessionPostureOrchestrate
			}))
			started, err := startRun(ctx, mgr, "sess-1", "plan", "1.0.1")
			testutil.FailErr(t, "start workflow", err)
			before, err := st.Sessions.Get(ctx, "sess-1")
			testutil.FailErr(t, "read chat in workflow", err)

			runs := &unreadRuns{RunReader: mgr.Controls.Runs, vars: started.ID}
			mgr.Controls.Runs = runs
			var unread *noticeerr.UnreadError
			if err := act(mgr, started); !errors.Is(err, errStoreUnread) || !errors.As(err, &unread) {
				t.Fatalf("unread posture: %v", err)
			}
			held, err := mgr.Store.Runs.Get(ctx, started.ID)
			testutil.FailErr(t, "read held run", err)
			chat, err := st.Sessions.Get(ctx, "sess-1")
			testutil.FailErr(t, "read held chat", err)
			if held.Status != started.Status || held.Revision != started.Revision || chat.Posture != before.Posture {
				t.Fatalf("run is %s at %d and the chat %s; want %s at %d and %s",
					held.Status, held.Revision, chat.Posture, started.Status, started.Revision, before.Posture)
			}

			runs.vars = ""
			testutil.FailErr(t, name+" once the store works", act(mgr, started))
			ended, err := mgr.Store.Runs.Get(ctx, started.ID)
			testutil.FailErr(t, "read ended run", err)
			if !ended.Status.IsTerminal() {
				t.Fatalf("run is %s", ended.Status)
			}
			next, err := mgr.Store.Runs.ActiveBySession(ctx, "sess-1")
			testutil.FailErr(t, "read next run", err)
			posture, err := mgr.Controls.BaselinePosture(ctx, next, api.SessionPostureSpec)
			testutil.FailErr(t, "read next posture", err)
			if posture != api.SessionPostureOrchestrate {
				t.Fatalf("the chat goes on with %q", posture)
			}
		})
	}
}

// A damaged record will never name a posture, so it doesn't keep the chat in
// its workflow.
func TestADamagedRecordDoesNotKeepAWorkflowOpen(t *testing.T) {
	ctx := t.Context()
	mgr, _, _, _ := testManagerWithRegistry(t)
	started, err := startRun(ctx, mgr, "sess-1", "plan", "1.0.1")
	testutil.FailErr(t, "start workflow", err)
	mgr.Controls.Runs = &unreadRuns{RunReader: mgr.Controls.Runs, vars: started.ID, varsErr: runstate.ErrVariablesDamaged}
	_, err = mgr.Controls.Exit(ctx, "sess-1", started.ID, started.Revision, "left")
	testutil.FailErr(t, "leave a workflow with a damaged record", err)
	next, err := mgr.Store.Runs.ActiveBySession(ctx, "sess-1")
	testutil.FailErr(t, "read next run", err)
	posture, err := mgr.Controls.BaselinePosture(ctx, next, "")
	testutil.FailErr(t, "read next posture", err)
	if posture != api.SessionPostureSpec {
		t.Fatalf("the chat goes on with %q", posture)
	}
}

// The run a tree of workflows started from is known or the act waits: a child
// whose parent cannot be read isn't the root.
func TestAChildWorkflowIsNotTheRootOfAnUnreadParent(t *testing.T) {
	ctx := t.Context()
	mgr, _, _, projectDir := testManagerWithRegistry(t)
	parent := &api.WorkflowRun{
		SessionID: "sess-1", WorkflowID: "plan", WorkflowVersion: "1.0.1",
		Status: api.WorkflowRunStatusPausedOnChild, CurrentPhase: "execute",
	}
	testutil.FailErr(t, "create parent", mgr.Store.State.CreateState(ctx, parent, projectDir, nil))
	child := &api.WorkflowRun{
		SessionID: "sess-1", WorkflowID: "plan", WorkflowVersion: "1.0.1",
		Status: api.WorkflowRunStatusRunning, CurrentPhase: "research", ParentRunID: &parent.ID,
	}
	testutil.FailErr(t, "create child", mgr.Store.State.CreateState(ctx, child, projectDir, nil))

	runs := &unreadRuns{RunReader: mgr.Controls.Runs, runs: parent.ID}
	mgr.Controls.Runs = runs
	for name, act := range map[string]func() error{
		"stop":  func() error { return mgr.Controls.StopSession(ctx, "sess-1", "user stopped") },
		"start": func() error { _, err := startRun(ctx, mgr, "sess-1", "options", "1.0.1"); return err },
	} {
		if err := act(); !errors.Is(err, errStoreUnread) {
			t.Errorf("%s below an unread parent: %v", name, err)
		}
		for _, want := range []*api.WorkflowRun{parent, child} {
			got, err := mgr.Store.Runs.Get(ctx, want.ID)
			testutil.FailErr(t, "read run", err)
			if got.Status != want.Status {
				t.Errorf("%s left a run of the tree %s, want %s", name, got.Status, want.Status)
			}
		}
	}

	runs.runs = ""
	testutil.FailErr(t, "stop once the store works", mgr.Controls.StopSession(ctx, "sess-1", "user stopped"))
	for _, run := range []*api.WorkflowRun{parent, child} {
		got, err := mgr.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "read ended run", err)
		if got.Status != api.WorkflowRunStatusCanceled {
			t.Errorf("run of the tree is %s", got.Status)
		}
	}

	gone := "gone"
	root, err := mgr.Controls.RootRun(ctx, &api.WorkflowRun{ID: "orphan", ParentRunID: &gone})
	testutil.FailErr(t, "root of a run whose parent is gone", err)
	if root.ID != "orphan" || runstate.IsAmbientRun(root) {
		t.Fatalf("root = %+v", root)
	}
}
