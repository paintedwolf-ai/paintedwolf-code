package session_test

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

// windowLease is the running stage of a desktop program that the sandbox has
// refused what it can do without.
type windowLease struct{}

func (windowLease) Refusals() confine.SandboxRefusals {
	return confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{
		{Operation: "user-preference-read", Target: "com.example.input", Process: "viewer", Count: 2, Recovery: confine.RecoverHostExecution},
		{Operation: "iokit-open", Target: "ExampleDisplayClient", Process: "viewer", Count: 1, Recovery: confine.RecoverHostExecution},
	}}
}
func (windowLease) LineageID() string                           { return "" }
func (windowLease) ObservedHosts() []confine.EgressHost         { return nil }
func (windowLease) OnListening(func()) bool                     { return true }
func (windowLease) Listening(context.Context) ([]uint16, error) { return nil, nil }
func (windowLease) HostsOmitted() int                           { return 0 }

// A program that works on after refusals puts nothing in front of what the
// person writes. Only its failure, with the job going on, is told, and once.
func TestARunningProgramsRefusalsDoNotPrecedeAUserMessage(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	ctx := t.Context()
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: rec, Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	wirePromptTestManager(t, mgr)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()}))
	projectID := session.RegisterProjectContextForTest(t, mgr, store.DB(), t.TempDir())
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, projectID)
	testutil.FailErr(t, "create session", err)

	jobs := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{Refused: mgr.Processes.HandleCommandRefusal})
	t.Cleanup(func() { _ = jobs.Lifecycle.Close(context.Background()) })
	mgr.SetBackgroundRegistry(jobs)
	handle, err := jobs.StartProgram(ctx, bgprocess.ProgramJobSpec{
		SessionID: sess.ID, ProjectID: projectID, CommandLine: "./viewer", OriginTool: "command", ToolCallID: "call-1",
		Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			<-ctx.Done()
			return bgprocess.ProgramJobResult{ExitCode: 130}, ctx.Err()
		},
	})
	testutil.FailErr(t, "start the program", err)
	settle := jobs.AttachProgramStage(sess.ID, handle, bgprocess.ProgramStage{Boundary: confine.Boundary{Applied: true}, Lease: windowLease{}})

	// reports counts the requests of one user message that tell of the refusals.
	reports := func(text string) (told int) {
		before := len(rec.AllRequests())
		_, err := mgr.Submissions.Prompt(ctx, sess.ID, text)
		testutil.FailErr(t, "send "+text, err)
		requests := rec.AllRequests()
		if len(requests) == before {
			t.Fatalf("%q reached no model", text)
		}
		for _, message := range requests[len(requests)-1].Messages {
			told += strings.Count(message.Content, "ExampleDisplayClient")
		}
		return told
	}
	for _, text := range []string{"make the window wider", "and centre it"} {
		mgr.Processes.NudgeUntoldProcessRefusal(ctx, sess.ID, []string{handle}, false)
		if told := reports(text); told != 0 {
			t.Fatalf("%q came with %d reports of refusals the program did not need", text, told)
		}
	}

	refusals := windowLease{}.Refusals()
	settle(bgprocess.StageEnd{Refusals: refusals, Programs: confine.ProgramRefusals{Failed: confine.RefusedPrograms{
		{Program: "viewer", Commands: []string{"./viewer"}, Refusals: refusals},
	}}})
	jobs.ProgramWentOn(context.WithoutCancel(ctx), sess.ID, handle)
	testutil.WaitFor(t, "the failure is queued", func() bool { return len(mgr.Coordinator.Guidance.PendingIDs(ctx, sess.ID)) == 1 })
	if told := reports("what happened?"); told != 1 {
		t.Fatalf("the failure of a refused program was told %d times, want once", told)
	}
}
