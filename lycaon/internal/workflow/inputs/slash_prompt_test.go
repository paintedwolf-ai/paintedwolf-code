package inputs_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

func userRowByID(t *testing.T, mgr *workflow.RunManager, sessionID, messageID string) api.Message {
	t.Helper()
	msgs, err := mgr.TranscriptStore.GetMessages(context.Background(), sessionID)
	testutil.FailErr(t, "Sessions.GetMessages", err)
	for _, msg := range msgs {
		if msg.ID == messageID {
			return msg
		}
	}
	t.Fatalf("no transcript row with id %q in %d messages", messageID, len(msgs))
	return api.Message{}
}

func TestSlashStartEchoesSubmissionIDOnUserRow(t *testing.T) {
	mgr, sessionID, _, _ := testWorkflowManager(t)
	ctx := context.Background()
	submissionID := uuid.NewString()

	_, handled, err := mgr.Slash.TrySlashPrompt(ctx, sessionID, "/plan", submissionID)
	testutil.FailErr(t, "mgr.Slash.TrySlashPrompt", err)
	if !handled {
		t.Fatal("expected /plan slash handled")
	}
	active, err := mgr.Store.Runs.ActiveBySession(ctx, sessionID)
	testutil.FailErr(t, "mgr.GetActive", err)

	row := userRowByID(t, mgr, sessionID, submissionID)
	if row.Role != api.MessageRoleUser {
		t.Fatalf("role = %q want user", row.Role)
	}
	if row.Content != "/plan" {
		t.Fatalf("content = %q want /plan", row.Content)
	}
	if row.WorkflowRunID != active.ID {
		t.Fatalf("workflow_run_id = %q want %q", row.WorkflowRunID, active.ID)
	}
}

func TestSlashStartWithoutSubmissionIDStillMintsUserRow(t *testing.T) {
	mgr, sessionID, _, _ := testWorkflowManager(t)
	ctx := context.Background()

	_, handled, err := mgr.Slash.TrySlashPrompt(ctx, sessionID, "/plan", "")
	testutil.FailErr(t, "mgr.Slash.TrySlashPrompt", err)
	if !handled {
		t.Fatal("expected /plan slash handled")
	}
	msgs, err := mgr.TranscriptStore.GetMessages(ctx, sessionID)
	testutil.FailErr(t, "Sessions.GetMessages", err)
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleUser && msg.Content == "/plan" {
			if msg.ID == "" {
				t.Fatal("slash user row has empty id")
			}
			return
		}
	}
	t.Fatal("no /plan user row in transcript")
}

func TestSlashStartLeavesSessionStatusToTurns(t *testing.T) {
	mgr, sessionID, _, _ := testWorkflowManager(t)
	ctx := context.Background()
	woke := false
	mgr.Children.EnsurePhaseWork = func(_ context.Context, _ *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if req.NudgeCoordinator {
			woke = true
		}
		return workflow.WakeOutcomeWoken, nil
	}
	before, err := mgr.Policy.Sessions.Get(ctx, sessionID)
	testutil.FailErr(t, "Sessions.Get before", err)

	_, handled, err := mgr.Slash.TrySlashPrompt(ctx, sessionID, "/plan test request", uuid.NewString())
	testutil.FailErr(t, "mgr.Slash.TrySlashPrompt", err)
	if !handled {
		t.Fatal("expected /plan slash handled")
	}
	if !woke {
		t.Fatal("expected initial-phase wake for human start")
	}
	// Status is set by the turn: a busy start has no idle-setter when the
	// wake consumer is absent, blocking admission and quiescence.
	after, err := mgr.Policy.Sessions.Get(ctx, sessionID)
	testutil.FailErr(t, "Sessions.Get after", err)
	if after.Status != before.Status {
		t.Fatalf("status changed %q -> %q; start must not own status", before.Status, after.Status)
	}
}

func TestHumanStartLeasesStartingWorkflowActivity(t *testing.T) {
	mgr, sessionID, _, _ := testWorkflowManager(t)
	ctx := context.Background()
	hub := events.NewMemoryHub()
	publisher := &events.Publisher{Hub: hub}
	mgr.Publication.Events = publisher
	mgr.Starts.Events = publisher
	stream, unsubscribe, err := hub.Subscribe(ctx, events.Subscription{Project: testdbseed.DefaultProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "hub.Subscribe", err)
	defer unsubscribe()

	_, handled, err := mgr.Slash.TrySlashPrompt(ctx, sessionID, "/plan", uuid.NewString())
	testutil.FailErr(t, "mgr.Slash.TrySlashPrompt", err)
	if !handled {
		t.Fatal("expected /plan slash handled")
	}

	var edges []api.ActivityEvent
	for len(edges) < 2 {
		select {
		case envelope := <-stream:
			if envelope.Topic != api.EventTopicActivity {
				continue
			}
			var event api.ActivityEvent
			testutil.FailErr(t, "decode activity", json.Unmarshal(envelope.Data, &event))
			if event.Kind == api.ActivityKindStartingWorkflow {
				edges = append(edges, event)
			}
		case <-t.Context().Done():
			t.Fatalf("timeout: %d starting_workflow edges, want 2", len(edges))
		}
	}
	if edges[0].Status != api.ActivityStatusActive || edges[1].Status != api.ActivityStatusDone {
		t.Fatalf("statuses = %q, %q want active, done", edges[0].Status, edges[1].Status)
	}
	if edges[0].ActivityID == "" || edges[1].ActivityID != edges[0].ActivityID {
		t.Fatalf("activity ids = %q, %q want one non-empty id", edges[0].ActivityID, edges[1].ActivityID)
	}
	if edges[0].SessionID != sessionID {
		t.Fatalf("session_id = %q want %q", edges[0].SessionID, sessionID)
	}
}

func TestSlashExitEchoesSubmissionIDAndStampsRun(t *testing.T) {
	mgr, sessionID, _, _ := testWorkflowManager(t)
	ctx := context.Background()

	_, handled, err := mgr.Slash.TrySlashPrompt(ctx, sessionID, "/plan", uuid.NewString())
	testutil.FailErr(t, "mgr.Slash.TrySlashPrompt /plan", err)
	if !handled {
		t.Fatal("expected /plan slash handled")
	}
	active, err := mgr.Store.Runs.ActiveBySession(ctx, sessionID)
	testutil.FailErr(t, "mgr.GetActive", err)

	exitSubmissionID := uuid.NewString()
	_, handled, err = mgr.Slash.TrySlashPrompt(ctx, sessionID, "/exit", exitSubmissionID)
	testutil.FailErr(t, "mgr.Slash.TrySlashPrompt /exit", err)
	if !handled {
		t.Fatal("expected /exit slash handled")
	}

	row := userRowByID(t, mgr, sessionID, exitSubmissionID)
	if row.Role != api.MessageRoleUser {
		t.Fatalf("role = %q want user", row.Role)
	}
	if row.Content != "/exit" {
		t.Fatalf("content = %q want /exit", row.Content)
	}
	if row.WorkflowRunID != active.ID {
		t.Fatalf("workflow_run_id = %q want %q", row.WorkflowRunID, active.ID)
	}
}

// An exit command is for the run that was active when the person sent it. Run
// again after a crash it ends that run if it is still open, and nothing else.
func TestAnExitThatRunsAgainEndsOnlyItsOwnRun(t *testing.T) {
	for _, child := range []bool{false, true} {
		for _, ended := range []bool{false, true} {
			t.Run(fmt.Sprintf("child=%v ended=%v", child, ended), func(t *testing.T) {
				mgr, sessionID, _, _ := testWorkflowManager(t)
				ctx := t.Context()
				_, _, err := mgr.Slash.TrySlashPrompt(ctx, sessionID, "/plan", uuid.NewString())
				testutil.FailErr(t, "start the workflow", err)
				target, err := mgr.Store.Runs.ActiveBySession(ctx, sessionID)
				testutil.FailErr(t, "read the active run", err)
				if child {
					parent := target
					target = &api.WorkflowRun{
						ID: uuid.NewString(), SessionID: sessionID, WorkflowID: parent.WorkflowID,
						WorkflowVersion: parent.WorkflowVersion, ParentRunID: &parent.ID,
						Status: api.WorkflowRunStatusRunning, CurrentPhase: parent.CurrentPhase,
					}
					parentVars, varsErr := mgr.Store.Runs.GetScaffoldVars(ctx, parent.ID)
					testutil.FailErr(t, "read parent vars", varsErr)
					if parentVars == nil {
						parentVars = map[string]any{}
					}
					parentVars["child_run"] = map[string]any{"id": target.ID}
					testutil.FailErr(t, "bind child on parent", mgr.Store.State.UpdateVars(ctx, parent, "", parentVars))
					parent, err = mgr.Store.Runs.Get(ctx, parent.ID)
					testutil.FailErr(t, "reload parent", err)
					parent.Status = api.WorkflowRunStatusPausedOnChild
					testutil.FailErr(t, "pause the parent", runstatetest.Save(ctx, mgr.Store, parent))
					testutil.FailErr(t, "create the child", runstatetest.Start(ctx, mgr.Store, target, "", nil))
				}

				exitID := uuid.NewString()
				if ended {
					_, _, err = mgr.Slash.TrySlashPrompt(ctx, sessionID, "/exit", exitID)
					testutil.FailErr(t, "exit", err)
				} else {
					testutil.FailErr(t, "store the message only", mgr.Transcript.Append(ctx, sessionID, api.Message{
						ID: exitID, Role: api.MessageRoleUser, Content: "/exit", WorkflowRunID: target.ID,
					}))
				}
				next := ""
				if ended {
					later, err := mgr.Store.Runs.ActiveBySession(ctx, sessionID)
					testutil.FailErr(t, "read the run after the exit", err)
					if later != nil {
						next = later.ID
					}
				}

				_, handled, err := mgr.Slash.TrySlashPrompt(ctx, sessionID, "/exit", exitID)
				testutil.FailErr(t, "run the exit again", err)
				if !handled {
					t.Fatal("the exit was not handled")
				}
				got, err := mgr.Store.Runs.Get(ctx, target.ID)
				testutil.FailErr(t, "read the exited run", err)
				if !got.Status.IsTerminal() {
					t.Errorf("the run is %s after the exit ran again", got.Status)
				}
				if child || next != "" {
					active, err := mgr.Store.Runs.ActiveBySession(ctx, sessionID)
					testutil.FailErr(t, "read the active run", err)
					if active == nil || active.ID == target.ID || (next != "" && active.ID != next) {
						t.Errorf("active run = %+v, want the one that followed (%s)", active, next)
					}
				}
			})
		}
	}
}
