package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/resourcelifecycle"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type windowPassKey struct{}

// heldWindowPass keeps the closing window's Git read running until its context ends.
type heldWindowPass struct {
	entered chan struct{}
	ended   atomic.Bool
}

func (h *heldWindowPass) HeadState(ctx context.Context, _ string) gitstate.State {
	if ctx.Value(windowPassKey{}) != nil {
		h.entered <- struct{}{}
		<-ctx.Done()
		h.ended.Store(true)
	}
	return gitstate.State{Repo: gitstate.RepoAbsent}
}

func (*heldWindowPass) RefLogHead(context.Context, string, int) ([]gitstate.RefLogEntry, error) {
	return nil, nil
}

// windowClosingModel closes a command window during the turn, detached from the turn's
// cancellation as a command does once its process has exited.
type windowClosingModel struct {
	modelcall.LLMClient
	once   sync.Once
	window *sourceledger.OpenCommandWindow
}

func (m *windowClosingModel) closeWindow(ctx context.Context) {
	m.once.Do(func() { _ = m.window.Close(context.WithValue(context.WithoutCancel(ctx), windowPassKey{}, true)) })
}

func (m *windowClosingModel) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	m.closeWindow(ctx)
	return m.LLMClient.Complete(ctx, req)
}

func (m *windowClosingModel) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	m.closeWindow(ctx)
	return m.LLMClient.Stream(ctx, req)
}

func TestQuitEndsTheWindowPassATurnWaitsFor(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	model := &windowClosingModel{LLMClient: llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{Pattern: ".*", Text: "Ready."}},
	})}
	cfg.TestLLMClient, cfg.TestDecider = model, nonAbstainingDecider{}
	app, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "build", err)
	t.Cleanup(func() { _ = app.Close() })

	root := t.TempDir()
	rootID := testdbseed.InsertProjectRoot(t, app.DB, testdbseed.DefaultProjectID, root)
	chat, err := app.Sessions.Manager.Chats.CreateForProject(t.Context(), testdbseed.DefaultProjectID, wire.SessionPostureBuild)
	testutil.FailErr(t, "create chat", err)
	model.window, err = app.Server.Sources.Workspace.SourceLedger.Commands.OpenCommandWindow(t.Context(), sourceledger.CommandWindowInput{
		ProjectID: testdbseed.DefaultProjectID, Roots: []sourceledger.RootSpec{{ID: rootID, Path: root}},
		SessionID: chat.ID, ToolName: "command", CommandLine: "make",
	})
	testutil.FailErr(t, "open command window", err)
	held := &heldWindowPass{entered: make(chan struct{}, 1)}
	app.Server.Sources.Workspace.SourceLedger.Git.SetGitReader(held)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+chat.ID+"/prompts",
		strings.NewReader(`{"operation_id":"00000000-0000-4000-8000-0000000000e1","text":"Run make."}`))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	app.Server.ServeHTTP(response, req)
	if response.Code >= http.StatusMultipleChoices {
		t.Fatalf("submit prompt = %d: %s", response.Code, response.Body.String())
	}
	testutil.Receive(t, "the window's last pass starts", held.entered)

	testutil.FailErr(t, "close", app.Close())
	if !held.ended.Load() {
		t.Error("the window's pass was still running after the close")
	}
	if left := app.resources.lifecycle.Tracked(resourcelifecycle.DeviceScope()); len(left) != 0 {
		t.Errorf("resources left unreleased: %v", left)
	}
}
