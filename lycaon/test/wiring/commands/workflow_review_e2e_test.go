package commands

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/worker"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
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
	// A checklist lets the chat's changes reach the review.
	s.h.SeedProgress(t, t.Context(), s.session)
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
	asked := writeAsks(t, host, s, path, func() string { return s.session }, func() error {
		_, err := s.h.Sessions.Manager.Submissions.Prompt(t.Context(), s.session, "write the file")
		return err
	})
	_, err := os.Stat(filepath.Join(s.dir, path))
	if landed := err == nil; landed == asked {
		t.Fatalf("asked = %v and landed = %v for %s; the results say %v", asked, landed, path, s.codes(t, s.session))
	}
	return asked
}

// codes lists what the results of a session's calls say.
func (s *commandProgramSession) codes(t *testing.T, session string) []string {
	t.Helper()
	messages, err := s.h.Store.Transcript.GetMessages(t.Context(), session)
	testutil.FailErr(t, "read transcript", err)
	var codes []string
	for _, m := range messages {
		if m.ToolResult != nil {
			codes = append(codes, m.ToolResult.Codes...)
		}
	}
	return codes
}

// worker claims one task to write the file. It returns the worker's session,
// empty until it has one, and its run.
func (s *commandProgramSession) worker(t *testing.T) (func() string, func() error) {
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
	return workerSession, func() error {
		_, err := wiring.WiringWorkerExecutor(s.h).Execute(t.Context(), *claimed, worker.RunContextForTask(*claimed, s.dir))
		return err
	}
}

func (s *commandProgramSession) workerWriteAsks(t *testing.T, host *programHost, path string) bool {
	t.Helper()
	session, run := s.worker(t)
	return writeAsks(t, host, s, path, session, run)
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
	chat.h.SeedProgress(t, t.Context(), chat.session)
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

var errRunUnread = errors.New("run cannot be read")

// unreadCaller fails every read of one workflow run while it is armed.
type unreadCaller struct {
	runstate.RunsRepository
	run   string
	armed atomic.Bool
}

func (r *unreadCaller) Get(ctx context.Context, id string) (*wire.WorkflowRun, error) {
	if id == r.run && r.armed.Load() {
		return nil, errRunUnread
	}
	return r.RunsRepository.Get(ctx, id)
}

// readThen reads path, changes it with one call and finishes.
func readThen(path, tool string, args map[string]any) *llmtest.KickDrivenMock {
	var calls atomic.Int32
	return llmtest.NewKickDrivenMock(llmtest.KickDrivenConfig{Fallback: func(context.Context, llmtest.Snapshot) modelcall.Completion {
		switch calls.Add(1) {
		case 1:
			return modelcall.Completion{ToolCalls: []wire.ToolCall{{ID: uuid.NewString(), Name: "command", Args: map[string]any{"command": "cat " + path}}}}
		case 2:
			return modelcall.Completion{ToolCalls: []wire.ToolCall{{ID: uuid.NewString(), Name: tool, Args: args}}}
		default:
			return modelcall.Completion{Content: "Finished."}
		}
	}})
}

// While the review of a calling workflow cannot be read, no way of writing lands
// a change or asks a person. The turn ends held, and the next one asks again.
func TestUnreadWorkflowReviewHoldsTheTurn(t *testing.T) {
	host := newProgramHost(t)
	s, caller := startReviewedWorkflow(t, host, &workflowdef.PhaseContentReview{}, nil)
	called := workflowdef.Manifest{ID: "called-" + uuid.NewString(), Version: "1.0.0", PhaseDefs: []workflowdef.PhaseDef{{ID: "build", Next: "done"}, {ID: "done"}}}
	host.h.RegisterManifest(called)
	manager := s.h.Workflows.Manager
	_, err := manager.Children.InvokeChild(t.Context(), caller.ID, workflowdef.InvokeWorkflowSpec{WorkflowID: called.ID, Version: called.Version, Blueprint: workflowdef.ChildBlueprintNone})
	testutil.FailErr(t, "call workflow", err)
	// The checklist belongs to the run the chat is in.
	s.h.SeedProgress(t, t.Context(), s.session)
	runs := &unreadCaller{RunsRepository: manager.Policy.Runs, run: caller.ID}
	manager.Policy.Runs = runs

	const before = "package a\n\nfunc Old() {}\n"
	calls := map[string]func(path string) map[string]any{
		"code_rewrite": func(path string) map[string]any {
			return map[string]any{"pattern": "Old", "rewrite": "New", "path": path}
		},
		"command": func(path string) map[string]any { return map[string]any{"command": "printf 'package b\\n' > " + path} },
	}
	for tool, args := range calls {
		for _, who := range []string{"chat", "worker"} {
			t.Run(who+"/"+tool, func(t *testing.T) {
				runs.armed.Store(true)
				path := who + "-" + tool + ".go"
				testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(s.dir, path), []byte(before), 0o644))
				host.models.use(s.session, readThen(path, tool, args(path)))
				changing := func() string { return s.session }
				if who == "chat" {
					held, err := s.h.Sessions.Manager.Submissions.Prompt(t.Context(), s.session, "write the file")
					testutil.FailErr(t, "run the turn", err)
					if !held.IsCloseoutBlocked() || held.CloseoutBlocked.Code != turnsettlement.WorkflowUnreadCode {
						t.Errorf("turn ended %q, blocked by %+v, want it held", held.Outcome, held.CloseoutBlocked)
					}
				} else {
					session, run := s.worker(t)
					if err := run(); err == nil {
						t.Error("the worker's round ended as if its change had landed")
					}
					changing = session
				}
				content, err := os.ReadFile(filepath.Join(s.dir, path))
				testutil.FailErr(t, "read source", err)
				if string(content) != before {
					t.Errorf("the change landed: %q", content)
				}
				if codes := s.codes(t, changing()); !slices.Contains(codes, policycode.WorkflowReviewUnread.String()) {
					t.Errorf("the results say %v, none that the review could not be read", codes)
				}
				pending, err := s.h.Sessions.Checkpoints.ListPending(t.Context(), changing(), nil)
				testutil.FailErr(t, "list questions", err)
				if len(pending) != 0 {
					t.Errorf("a person was asked: %+v", pending)
				}
				runs.armed.Store(false)
				if who == "chat" && !s.chatWriteAsks(t, host, "next-"+path) {
					t.Error("the next turn wrote and nobody was asked")
				}
			})
		}
	}
}
