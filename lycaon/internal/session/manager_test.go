package session

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testtool"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

// testMockConfig loads the same command-program responses as the runtime fixture.
func testMockConfig(t *testing.T) *llm.MockConfig {
	t.Helper()
	cfg, err := llm.LoadMockConfig()
	if err != nil {
		t.Fatalf("load mock config: %v", err)
	}
	return cfg
}

// newStubCommandRegistry adds a command stub to the read and write stubs.
func newStubCommandRegistry(t *testing.T) *toolstest.Registry {
	t.Helper()
	registry := toolstest.NewRegistry()
	testutil.FailErr(t, "register command stub", registry.Register("command", func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
		program, _ := args["command"].(string)
		return "ran " + program, nil
	}))
	return registry
}

func newTestManager(t *testing.T) (*Host, *store.Repositories) {
	t.Helper()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	return newTestManagerWithStore(t, sessionStore), sessionStore
}

func newTestManagerWithStore(t *testing.T, persistence *store.Repositories) *Host {
	t.Helper()
	registry := newStubCommandRegistry(t)
	mgr := NewHost(persistence, Models{Client: llm.NewMockProvider(testMockConfig(t)), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, registry)
	oartest.InstallCloseoutPolicy(t, mgr)
	mgr.Coordinator.Guards.SetToolMetadata(testtool.RegistryInvoker{Registry: registry})
	// Rewind checkpoints use a state root separate from the project.
	mgr.SetDataDir(t.TempDir())
	t.Cleanup(func() {
		ctx := context.Background()
		mgr.BeginEngineShutdown()
		mgr.Coordinator.WaitForTurns(ctx)
		testutil.FailErr(t, "drain test manager host", mgr.WaitForEngineShutdown(ctx))
	})
	return mgr
}

func newRootedTestManager(t *testing.T) (*Host, *store.Repositories, string) {
	t.Helper()
	mgr, store := newTestManager(t)
	return mgr, store, attachTestProject(t, mgr, store)
}

func attachTestProject(t *testing.T, mgr *Host, persistence *store.Repositories) string {
	t.Helper()
	projects := project.NewSQLRegistry(persistence.DB())
	created, err := projects.Create(context.Background(), project.CreateParams{Roots: []project.AttachRootParams{{
		Path: t.TempDir(),
	}}})
	testutil.FailErr(t, "create test project", err)
	mgr.SetProjectRegistry(projects)
	return created.ID
}

func TestPromptTextResponse(t *testing.T) {
	mgr, store := newTestManager(t)
	ctx := context.Background()

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)

	resp, err := mgr.Submissions.Prompt(ctx, sess.ID, "hello")
	testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	if resp.MessageID == "" {
		t.Fatal("expected message id")
	}

	msgs, err := mgr.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "mgr.GetMessages failed", err)
	if len(msgs) != 2 {
		t.Fatalf("messages = %d, want 2", len(msgs))
	}
	if msgs[1].Role != api.MessageRoleAssistant {
		t.Fatalf("last role = %q", msgs[1].Role)
	}
}

func TestPromptWithToolCall(t *testing.T) {
	mgr, store, projectID := newRootedTestManager(t)
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load closeout hints", err)
	mgr.SetWorkflowHints(hints, nil)
	rejectFmt := guidance.NewStaticRejectFormatter(hints)
	mgr.SetRejectFormatter(rejectFmt)
	pipeline := testCoordinatorPreInvokePipeline(t)
	pipeline.EnableAnchor(oar.AnchorCoordinatorCloseoutCheck)
	mgr.SetOARPipeline(pipeline, oar.NewRenderer(rejectFmt, nil))
	ctx := context.Background()

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, projectID)
	testutil.FailErr(t, "create session in store", err)

	_, err = mgr.Submissions.Prompt(ctx, sess.ID, "read the readme")
	testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)

	msgs, err := mgr.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "mgr.GetMessages failed", err)
	if len(msgs) < 4 {
		t.Fatalf("messages = %d, want tool exchange and closeout", len(msgs))
	}
	if msgs[1].Role != api.MessageRoleAssistant {
		t.Fatalf("expected assistant message, got %+v", msgs[1])
	}
	if msgs[2].Role != api.MessageRoleTool {
		t.Fatalf("expected tool message, got %q", msgs[2].Role)
	}
	var final api.Message
	var reports int
	for _, message := range msgs {
		if message.Kind == api.MessageKindCompletionReport {
			final = message
			reports++
		}
	}
	if reports != 1 {
		t.Fatalf("completion reports = %d, want 1", reports)
	}
	if final.Role != api.MessageRoleAssistant || len(final.ToolCalls) != 0 {
		t.Fatalf("expected prose-only final assistant on its own row, got %+v", final)
	}
	if final.Grounding == nil || !final.Grounding.HostAssembled {
		t.Fatalf("uncited fixture should finish with the host's grounding: %+v", final.Grounding)
	}
	for _, cited := range final.Grounding.CitedEvidence {
		if !slices.Contains(msgs[2].EvidenceHandles, cited.Handle) {
			t.Fatalf("attached %+v, which the tool result %v did not record", cited, msgs[2].EvidenceHandles)
		}
	}
}

func TestMaxIterationCap(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	mgr, store, projectID := newRootedTestManager(t)
	if hintCfg, err := guidance.LoadHintConfig(extpacks.Bundled(config.PlatformPolicy)); err == nil {
		mgr.SetWorkflowHints(hintCfg, nil)
	}
	mgr.Limits.SetProvider(limitstest.Iterations(3))
	ctx := context.Background()

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, projectID)
	testutil.FailErr(t, "create session in store", err)

	_, err = mgr.Submissions.Prompt(ctx, sess.ID, "infinite loop")
	testutil.FailErr(t, "a final turn spent on a call still ends", err)

	msgs, err := mgr.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "mgr.GetMessages failed", err)
	last := msgs[len(msgs)-1]
	if last.Kind != api.MessageKindCompletionReport || last.Grounding == nil || !last.Grounding.HostAssembled || last.Grounding.Traced {
		t.Fatalf("closing = %+v, want a host assembled report", last)
	}
	if !strings.Contains(last.Content, "ended without a final answer") {
		t.Fatalf("closing does not say the answer is missing: %q", last.Content)
	}
	settled, err := store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read failed closeout session", err)
	if settled.Status != api.SessionStatusIdle {
		t.Fatalf("failed closeout status = %q, want idle", settled.Status)
	}
}

func TestSessionHistoryAccumulation(t *testing.T) {
	mgr, store := newTestManager(t)
	ctx := context.Background()

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)

	for i := 0; i < 3; i++ {
		if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "hello"); err != nil {
			testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
		}
	}

	msgs, err := mgr.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "mgr.GetMessages failed", err)
	if len(msgs) != 6 {
		t.Fatalf("messages = %d, want 6", len(msgs))
	}
	ids := map[string]struct{}{}
	for _, m := range msgs {
		if _, ok := ids[m.ID]; ok {
			t.Fatalf("duplicate message id %q", m.ID)
		}
		ids[m.ID] = struct{}{}
	}
	for i := 1; i < len(msgs); i++ {
		if msgs[i].CreatedAt.Before(msgs[i-1].CreatedAt) {
			t.Fatal("timestamps not monotonic")
		}
	}
}

func TestToolCallError(t *testing.T) {
	store := storetest.New(t, testdbseed.DefaultProjectID)
	reg := newStubCommandRegistry(t)
	reg.SetFail("command", fmt.Errorf("command failed"))
	mgr := NewHost(store, Models{Client: llm.NewMockProvider(testMockConfig(t)), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, reg)
	oartest.InstallCloseoutPolicy(t, mgr)
	mgr.Coordinator.Guards.SetToolMetadata(testtool.RegistryInvoker{Registry: reg})
	projectID := attachTestProject(t, mgr, store)
	ctx := context.Background()

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, projectID)
	testutil.FailErr(t, "create session in store", err)

	if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "read the readme"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}

	msgs, err := mgr.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "mgr.GetMessages failed", err)
	if len(msgs) < 3 {
		t.Fatalf("messages = %d", len(msgs))
	}
	if len(msgs[1].ToolCalls) == 0 || msgs[1].ToolCalls[0].Name != "command" {
		t.Fatalf("assistant tool calls = %+v, want command call", msgs[1].ToolCalls)
	}
	if msgs[2].Role != api.MessageRoleTool {
		t.Fatalf("role = %q", msgs[2].Role)
	}
	if msgs[2].ToolResult == nil {
		t.Fatalf("tool message missing ToolResult: %+v", msgs[2])
	}
	if msgs[2].ToolResult.ToolCallID != msgs[1].ToolCalls[0].ID || msgs[2].ToolResult.Tool != "command" {
		t.Fatalf("tool result pairing = (%q, %q), want (%q, command)", msgs[2].ToolResult.ToolCallID, msgs[2].ToolResult.Tool, msgs[1].ToolCalls[0].ID)
	}
	if msgs[2].ToolResult.Outcome != api.ToolResultOutcomeError {
		t.Fatalf("tool result outcome = %q, want %q", msgs[2].ToolResult.Outcome, api.ToolResultOutcomeError)
	}
	if !strings.Contains(msgs[2].Content, "command failed") {
		t.Fatalf("tool error content = %q, want stub error 'command failed'", msgs[2].Content)
	}
}

func TestConcurrentPrompts(t *testing.T) {
	mgr, store := newTestManager(t)
	ctx := context.Background()

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)

	done := make(chan error, 2)
	go func() { _, err := mgr.Submissions.Prompt(ctx, sess.ID, "hello one"); done <- err }()
	go func() { _, err := mgr.Submissions.Prompt(ctx, sess.ID, "hello two"); done <- err }()
	if err := <-done; err != nil {
		testutil.FailErr(t, "operation failed", err)
	}
	if err := <-done; err != nil {
		testutil.FailErr(t, "operation failed", err)
	}

	msgs, err := mgr.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "mgr.GetMessages failed", err)
	if len(msgs) != 4 {
		t.Fatalf("messages = %d, want 4", len(msgs))
	}
}
