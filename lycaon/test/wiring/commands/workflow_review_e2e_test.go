package commands

import (
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// startReviewedWorkflow starts a chat in the first of two working phases. The
// workflow states review, and its last working phase states phaseReview.
func startReviewedWorkflow(t *testing.T, host *programHost, review, phaseReview *workflowdef.PhaseContentReview) (*commandProgramSession, *wire.WorkflowRun) {
	t.Helper()
	id := "review-" + uuid.NewString()
	host.h.RegisterManifest(workflowdef.Manifest{
		ID: id, Version: "1.0.0", Controls: workflowdef.ManifestControls{ContentReview: review},
		PhaseDefs: []workflowdef.PhaseDef{{ID: "draft", Next: "build"}, {ID: "build", Next: "done", ContentReview: phaseReview}, {ID: "done"}},
	})
	s := host.program(t, "true", "")
	run, err := host.h.Workflows.Manager.Starts.StartHuman(t.Context(), s.session, wire.StartWorkflowRunRequest{
		WorkflowID: id, WorkflowVersion: "1.0.0", Request: "Change the sources.",
	})
	testutil.FailErr(t, "start workflow", err)
	return s, run
}

func (s *commandProgramSession) advance(t *testing.T, run *wire.WorkflowRun) {
	t.Helper()
	before := run.CurrentPhase
	advanced, err := s.h.Workflows.Manager.Phases.Advance(t.Context(), run.ID)
	testutil.FailErr(t, "advance from "+before, err)
	if advanced.CurrentPhase == before {
		t.Fatalf("the run stayed in %s", before)
	}
}

// writeAsks lets run write path through a command and reports whether a person
// was asked to review it. The answer is no.
func writeAsks(t *testing.T, host *programHost, s *commandProgramSession, path string, changing func() string, run func() error) bool {
	t.Helper()
	host.models.use(s.session, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: "write the file",
		ToolCalls: []llm.MockToolCall{{ID: uuid.NewString(), Name: "command", Args: map[string]any{
			"command": "mkdir -p " + filepath.Dir(path) + " && printf 'package a\n' > " + path,
		}}},
		FollowUpText: "Finished.",
	}}}))
	done := make(chan error, 1)
	go func() { done <- run() }()
	kind, asked := wire.CheckpointKindContentApply, false
	var finished error
	testutil.WaitFor(t, "the write settles", func() bool {
		select {
		case finished = <-done:
			return true
		default:
		}
		session := changing()
		if session == "" {
			return false
		}
		pending, err := s.h.Sessions.Checkpoints.ListPending(t.Context(), session, &kind)
		if err != nil || len(pending) == 0 {
			return false
		}
		asked = true
		_, err = s.h.Sessions.Checkpoints.ResolveCheckpoint(s.h.OwnerCtx(t, t.Context()), session, pending[0].ID, kind,
			nil, &hitl.ContentApplyResolve{Decision: wire.ContentApplyReject})
		testutil.FailErr(t, "decline the change", err)
		return false
	})
	testutil.FailErr(t, "run the write", finished)
	return asked
}

func (s *commandProgramSession) chatWriteAsks(t *testing.T, host *programHost, path string) bool {
	t.Helper()
	return writeAsks(t, host, s, path, func() string { return s.session }, func() error {
		_, err := s.h.Sessions.Manager.Submissions.Prompt(t.Context(), s.session, "write the file")
		return err
	})
}

func (s *commandProgramSession) workerWriteAsks(t *testing.T, host *programHost, path string) bool {
	t.Helper()
	task := wire.WorkerTask{ParentSessionID: s.session, Prompt: "write the file", Brief: "write", AgentType: "implementer",
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}}}
	testutil.FailErr(t, "set task defaults", worker.ApplyEnqueueDefaults(&task, project.ProjectScope{ProjectID: s.project, WorkspacePath: s.dir}, worker.DefaultWorkersConfig()))
	id, err := s.h.Workers.Queue.Enqueue(t.Context(), task)
	testutil.FailErr(t, "enqueue worker", err)
	claimed, err := s.h.Workers.Queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: s.project, ExecutionTarget: wire.ExecutionTargetLocal, ClaimedBy: "review"})
	testutil.FailErr(t, "claim worker", err)
	if claimed == nil || claimed.ID != id {
		t.Fatal("worker was not claimed")
	}
	workerSession := func() string {
		if job, ok := s.h.Workers.Queue.Get(id); ok {
			return job.ChildSessionID
		}
		return ""
	}
	return writeAsks(t, host, s, path, workerSession, func() error {
		_, err := wiring.WiringWorkerExecutor(s.h).Execute(t.Context(), *claimed, worker.RunContextForTask(*claimed, s.dir))
		return err
	})
}

// A workflow's review reaches every write made for it: in each phase, by the
// chat and by its workers. A chat nobody started a workflow in asks for none.
func TestWorkflowReviewReachesEveryWriteOfTheWorkflow(t *testing.T) {
	host := newProgramHost(t)
	s, run := startReviewedWorkflow(t, host, &workflowdef.PhaseContentReview{}, nil)
	for _, phase := range []string{"draft", "build"} {
		if !s.chatWriteAsks(t, host, "src/"+phase+".go") {
			t.Errorf("phase %s: the chat wrote and nobody was asked", phase)
		}
		if !s.workerWriteAsks(t, host, "src/worker-"+phase+".go") {
			t.Errorf("phase %s: a worker wrote and nobody was asked", phase)
		}
		if phase == "draft" {
			s.advance(t, run)
		}
	}
	chat := host.program(t, "true", "")
	if chat.chatWriteAsks(t, host, "src/chat.go") {
		t.Error("an ordinary chat asked for a review")
	}
}

// A phase's path patterns cover the paths they cover in every other rule.
func TestPhaseReviewPathsCoverTheirFiles(t *testing.T) {
	host := newProgramHost(t)
	for pattern, covers := range map[string]bool{"src": true, "src/**": true, "src/**/*.go": true, "**/*.go": true, "docs": false, "src/**/*.md": false} {
		t.Run(pattern, func(t *testing.T) {
			s, run := startReviewedWorkflow(t, host, nil, &workflowdef.PhaseContentReview{Paths: []string{pattern}})
			s.advance(t, run)
			if asked := s.chatWriteAsks(t, host, "src/deep/main.go"); asked != covers {
				t.Errorf("a write to src/deep/main.go asked = %v, want %v", asked, covers)
			}
		})
	}
}
