package session_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/contextpreparation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestContextPreparationProjectsWithoutAdvancingChat(t *testing.T) {
	fixture := setupContextualToolsFixture(t, api.SessionPostureSpec)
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
