package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type assignmentHistoryRunner struct {
	fakePromptRunner
	messages    []api.Message
	err         error
	childID     string
	jobID       string
	assignments []string
}

func (r *assignmentHistoryRunner) PromptWorker(ctx context.Context, sessionID, jobID, text, assignment string) (*promptresult.Result, error) {
	r.assignments = append(r.assignments, assignment)
	return r.fakePromptRunner.PromptWorker(ctx, sessionID, jobID, text, assignment)
}

func (r *assignmentHistoryRunner) GetWorkerJobMessages(ctx context.Context, childID, jobID string) ([]api.Message, error) {
	r.childID, r.jobID = childID, jobID
	if r.err != nil {
		return nil, r.err
	}
	reports, err := r.fakePromptRunner.GetWorkerJobMessages(ctx, childID, jobID)
	return append(append([]api.Message(nil), r.messages...), reports...), err
}

func TestExecuteRetryKeepsExistingAssignment(t *testing.T) {
	for _, attempt := range []int{1, 2} {
		runner := &assignmentHistoryRunner{messages: []api.Message{
			{ID: "assignment", Role: api.MessageRoleUser, WorkerID: "job-1", Content: "original rendered assignment",
				Kind: api.MessageKindWorkerAssignment, WorkerAssignment: &api.WorkerAssignmentMeta{Text: "original brief"}},
			{ID: "tool-result", Role: api.MessageRoleTool, WorkerID: "job-1", Content: "done"},
		}}
		exec := newTestWorkerExecutor(t, runner)
		_, err := exec.Execute(t.Context(), api.WorkerTask{
			ID: "job-1", ParentSessionID: "parent-1", ChildSessionID: "child-1",
			Prompt: "assignment rendered differently on retry", Brief: "fixture",
			AgentType: "implementer", Attempt: attempt,
		}, WorkerRunContext{ProjectDir: "/p"})
		testutil.FailErr(t, "execute worker retry", err)
		if runner.childID != "child-1" || runner.jobID != "job-1" {
			t.Fatalf("assignment history scope = %q/%q", runner.childID, runner.jobID)
		}
		if len(runner.spawnCalls) != 0 || len(runner.promptCalls) != 1 || runner.promptCalls[0].text != "" {
			t.Fatalf("attempt %d replayed assignment: spawns=%v prompts=%+v", attempt, runner.spawnCalls, runner.promptCalls)
		}
	}
}

func TestExecuteAssignmentHistoryFailureStopsPrompt(t *testing.T) {
	failure := errors.New("transcript unavailable")
	runner := &assignmentHistoryRunner{err: failure}
	exec := newTestWorkerExecutor(t, runner)
	_, err := exec.Execute(t.Context(), api.WorkerTask{
		ID: "job-1", ParentSessionID: "parent-1", ChildSessionID: "child-1",
		Prompt: "assignment", Brief: "fixture", AgentType: "implementer",
	}, WorkerRunContext{ProjectDir: "/p"})
	if !errors.Is(err, failure) || len(runner.promptCalls) != 0 {
		t.Fatalf("history failure: err=%v prompts=%+v", err, runner.promptCalls)
	}
}

// The coordinator's own text travels with the round to the row that delivers
// it: the spawn request of a new child, or the prompt of a reused one.
func TestExecuteCarriesTheCoordinatorAssignment(t *testing.T) {
	task := api.WorkerTask{
		ID: "job-1", ParentSessionID: "parent-1", Prompt: "rendered assignment", Assignment: "coordinator brief",
		Brief: "fixture", AgentType: "implementer",
	}
	t.Run("new child", func(t *testing.T) {
		runner := &assignmentHistoryRunner{}
		var spawned api.SpawnChildRequest
		runner.spawnChild = func(_ context.Context, parentID string, req api.SpawnChildRequest) (*api.Session, error) {
			spawned = req
			return &api.Session{ID: "child-1", ParentSessionID: parentID}, nil
		}
		_, err := newTestWorkerExecutor(t, runner).Execute(t.Context(), task, WorkerRunContext{ProjectDir: "/p"})
		testutil.FailErr(t, "execute", err)
		if spawned.Assignment != task.Assignment || spawned.WorkerJobID != task.ID || len(runner.promptCalls) != 1 || runner.promptCalls[0].text != "" {
			t.Fatalf("spawn = %+v prompts = %+v", spawned, runner.promptCalls)
		}
	})
	t.Run("reused child", func(t *testing.T) {
		runner := &assignmentHistoryRunner{}
		reused := task
		reused.ChildSessionID = "child-1"
		_, err := newTestWorkerExecutor(t, runner).Execute(t.Context(), reused, WorkerRunContext{ProjectDir: "/p"})
		testutil.FailErr(t, "execute", err)
		if len(runner.spawnCalls) != 0 || len(runner.promptCalls) != 1 || runner.promptCalls[0].text == "" || len(runner.assignments) != 1 || runner.assignments[0] != task.Assignment {
			t.Fatalf("prompts = %+v assignments = %q", runner.promptCalls, runner.assignments)
		}
	})
}
