package session_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/contextpreparation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestContextPreparationProjectsWithoutAdvancingChat(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	fixture := setupContextualToolsFixture(t, api.SessionPostureBuild)
	manager := fixture.Mgr
	manager.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	dir := t.TempDir()
	catalog, err := llm.NewProviderCatalogAt(filepath.Join(dir, "providers.local.yaml"))
	testutil.FailErr(t, "create preparation catalog", err)
	testutil.FailErr(t, "configure local preparation provider", catalog.Put(llm.ProviderEntry{ID: "preparation-test", Kind: "nativegen"}))
	testutil.FailErr(t, "reload preparation catalog", catalog.Reload())
	registry, err := llm.NewRegistry(t.Context(), catalog, credentialstest.Open(t, filepath.Join(dir, "credentials.age")), &nativegen.Availability{
		Initial: nativegen.Readiness{State: "ready", ContextTokens: 65536},
	})
	testutil.FailErr(t, "create preparation registry", err)
	registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
	policy, err := llm.NewPolicyStoreAt(filepath.Join(dir, "model-policy.yaml"))
	testutil.FailErr(t, "create preparation policy", err)
	manager.Coordinator.Model.LLMService = &llm.Service{Registry: registry, Router: llm.NewStaticModelRouter(policy)}
	testutil.FailErr(t, "select local model", fixture.Store.Sessions.UpdateSession(t.Context(), fixture.Sess.ID, func(sess *api.Session) {
		sess.Status = api.SessionStatusIdle
		sess.ProviderID, sess.Model = "preparation-test", nativegen.DefaultModelID
	}))
	for _, project := range []string{"", fixture.Sess.ProjectID} {
		_, req, ok, err := manager.Coordinator.ProjectNewChatRequest(t.Context(), project, api.HomeStartChoices{ProviderID: "preparation-test", Model: nativegen.DefaultModelID})
		testutil.FailErr(t, "project prefix without creating chat", err)
		if !ok || len(req.Messages) == 0 || len(req.Tools) == 0 {
			t.Fatalf("pre-session project %q: eligible=%t messages=%d tools=%d", project, ok, len(req.Messages), len(req.Tools))
		}
	}
	choices := api.HomeStartChoices{ProviderID: "preparation-test", Model: nativegen.DefaultModelID}
	_, prospective, ok, err := manager.Coordinator.ProjectNewChatRequest(t.Context(), "", choices)
	testutil.FailErr(t, "project fresh Home prefix", err)
	if !ok {
		t.Fatal("fresh Home projection unavailable")
	}
	draft, err := manager.Coordinator.Tools.Projects.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create Home draft", err)
	created, err := fixture.Store.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: choices.ProviderID, Model: choices.Model, Posture: api.SessionPostureBuild}, draft.ID)
	testutil.FailErr(t, "create real Home session", err)
	testutil.FailErr(t, "set coordinator session", fixture.Store.Sessions.UpdateSession(t.Context(), created.ID, func(sess *api.Session) { sess.AgentType = "coordinator"; sess.Status = api.SessionStatusIdle }))
	_, persisted, ok, err := manager.Coordinator.ProjectPreparationRequest(t.Context(), created.ID)
	testutil.FailErr(t, "project persisted Home prefix", err)
	if !ok {
		t.Fatal("persisted Home projection unavailable")
	}
	expected, actual := prospective.Messages[0].Content, persisted.Messages[0].Content
	if expected != actual {
		lhs, rhs := strings.Split(expected, "\n"), strings.Split(actual, "\n")
		for i := 0; i < min(len(lhs), len(rhs)); i++ {
			if lhs[i] != rhs[i] {
				t.Fatalf("first standing prefix difference at line %d: prospective %q, live %q", i, lhs[i], rhs[i])
			}
		}
		t.Fatalf("standing prefix length differs %d, %d", len(expected), len(actual))
	}
	beforeTools, err := json.Marshal(prospective.Tools)
	testutil.FailErr(t, "serialize prospective tools", err)
	afterTools, err := json.Marshal(persisted.Tools)
	testutil.FailErr(t, "serialize actual tools", err)
	if string(beforeTools) != string(afterTools) {
		t.Fatalf("tool declarations changed after session creation, %d versus %d", len(prospective.Tools), len(persisted.Tools))
	}
	before, err := fixture.Store.Sessions.Get(t.Context(), fixture.Sess.ID)
	testutil.FailErr(t, "read initial chat", err)
	candidate, err := manager.Coordinator.BuildPreparation(t.Context(), fixture.Sess.ID)
	testutil.FailErr(t, "project preparation candidate", err)
	if candidate.Key == "" || candidate.Run == nil {
		t.Fatalf("local chat produced no preparation candidate: status=%s provider=%s model=%s history=%v eligible=%v frame=%T", before.Status, before.ProviderID, before.Model, manager.Coordinator.Model.History != nil, registry.CanPrepareContext(before.ProviderID), manager.Coordinator.Assembly.Frame)
	}
	if candidate.Run(t.Context()) {
		t.Fatal("preparation loaded an absent model runtime")
	}
	repeated, err := manager.Coordinator.BuildPreparation(t.Context(), fixture.Sess.ID)
	testutil.FailErr(t, "repeat candidate projection", err)
	if repeated.Key != candidate.Key {
		t.Fatal("unchanged host facts produced a different candidate")
	}
	after, err := fixture.Store.Sessions.Get(t.Context(), fixture.Sess.ID)
	testutil.FailErr(t, "read projected chat", err)
	if before.CurrentTurn != after.CurrentTurn || before.Status != after.Status || before.CompactionGeneration != after.CompactionGeneration {
		t.Fatal("preparation changed authoritative chat state")
	}
	testutil.FailErr(t, "mark chat busy", fixture.Store.Sessions.UpdateSession(t.Context(), fixture.Sess.ID, func(sess *api.Session) { sess.Status = api.SessionStatusBusy }))
	busy, err := manager.Coordinator.BuildPreparation(t.Context(), fixture.Sess.ID)
	testutil.FailErr(t, "skip busy chat", err)
	if busy.Run != nil {
		t.Fatal("busy chat admitted preparation")
	}
}

func TestEngineShutdownJoinsContextPreparation(t *testing.T) {
	fixture := setupContextualToolsFixture(t, api.SessionPostureSpec)
	manager := fixture.Mgr
	manager.ContextPreparation.Stop()
	started, stopped := make(chan struct{}), make(chan struct{})
	manager.ContextPreparation = contextpreparation.New(func(context.Context, contextpreparation.Target) (contextpreparation.Candidate, error) {
		return contextpreparation.Candidate{Key: "candidate", Run: func(ctx context.Context) bool {
			close(started)
			<-ctx.Done()
			close(stopped)
			return false
		}}, nil
	})
	manager.ContextPreparation.Focus(t.Context(), fixture.Sess.ID, fixture.Sess.ProjectID)
	select {
	case <-started:
	case <-t.Context().Done():
		t.Fatal("preparation did not start")
	}
	manager.BeginEngineShutdown()
	testutil.FailErr(t, "join host shutdown", manager.WaitForEngineShutdown(t.Context()))
	select {
	case <-stopped:
	default:
		t.Fatal("host shutdown returned before preparation stopped")
	}
}
