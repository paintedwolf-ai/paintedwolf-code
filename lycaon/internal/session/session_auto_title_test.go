package session

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/policytest"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	ollamaprovider "github.com/lycaon/lycaon/internal/llm/providers/ollama"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/naming"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAutoTitleSessionIdempotentOnReplay(t *testing.T) {
	sessionFixture := storetest.New(t)

	t.Setenv("LYCAON_LLM_MOCK", "1")
	ctx := context.Background()

	reg := project.NewSQLRegistry(sessionFixture.DB())
	p, err := reg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create project", err)

	store := sessionFixture
	mock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: ".*", Text: "ok"},
	}})
	mgr := NewHost(store, Models{Client: mock, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetProjectRegistry(reg)
	hub := events.NewMemoryHub()
	publisher := &events.Publisher{Hub: hub, Lookup: project.ScopeLookup{Registry: reg}}
	mgr.SetEventPublisher(publisher)
	outbox := eventoutbox.New(sessionFixture.DB(), hub)
	store.SetEventOutbox(outbox, publisher)

	sess, err := sessionFixture.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: p.ID, Posture: api.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create session", err)

	userText := "Build a CLI todo tracker with SQLite persistence"

	eventsCh, unsubscribe, err := hub.Subscribe(ctx, events.Subscription{Project: p.ID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	defer unsubscribe()

	mgr.Chats.Naming.SessionFromPrompt(ctx, sess, userText)
	mgr.Chats.Naming.SessionFromPrompt(ctx, sess, userText)
	testutil.FailErr(t, "deliver session events", outbox.Wait(ctx))
	hub.FlushDebounced()

	got, err := store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get session", err)
	want := naming.NameSession(ctx, nil, userText)
	if got.Title != want {
		t.Fatalf("title = %q want %q", got.Title, want)
	}

	updated := 0
	for {
		select {
		case envelope := <-eventsCh:
			if envelope.Topic != api.EventTopicSession {
				continue
			}
			var ev api.SessionEvent
			if err := json.Unmarshal(envelope.Data, &ev); err != nil {
				testutil.FailErr(t, "decode session event", err)
			}
			if ev.Title != "" {
				updated++
			}
		default:
			if updated != 1 {
				t.Fatalf("session title event count = %d want 1", updated)
			}
			return
		}
	}
}

func TestTitleEventStatesTheStoredStatus(t *testing.T) {
	sessionFixture := storetest.New(t)
	ctx := context.Background()

	reg := project.NewSQLRegistry(sessionFixture.DB())
	p, err := reg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create project", err)

	store := sessionFixture
	mgr := NewHost(store, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetProjectRegistry(reg)
	hub := events.NewMemoryHub()
	publisher := &events.Publisher{Hub: hub, Lookup: project.ScopeLookup{Registry: reg}}
	mgr.SetEventPublisher(publisher)
	outbox := eventoutbox.New(sessionFixture.DB(), hub)
	store.SetEventOutbox(outbox, publisher)

	sess, err := sessionFixture.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: p.ID, Posture: api.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "set session busy", store.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
	testutil.FailErr(t, "deliver earlier events", outbox.Wait(ctx))

	eventsCh, unsubscribe, err := hub.Subscribe(ctx, events.Subscription{Project: p.ID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	defer unsubscribe()

	_, err = mgr.Chats.Naming.SetTitle(ctx, sess.ID, "Chess game")
	testutil.FailErr(t, "set title", err)
	testutil.FailErr(t, "deliver title event", outbox.Wait(ctx))
	hub.FlushDebounced()

	envelope := testutil.Receive(t, "title event", eventsCh)
	var ev api.SessionEvent
	testutil.FailErr(t, "decode session event", json.Unmarshal(envelope.Data, &ev))
	if envelope.Topic != api.EventTopicSession || ev.Title != "Chess game" || ev.Status != api.SessionStatusBusy || envelope.EntityRevision == 0 {
		t.Fatalf("title event on %q at revision %d = %+v, want the title with the stored busy status", envelope.Topic, envelope.EntityRevision, ev)
	}
}

func TestAutoNameProjectSkipsNonDraft(t *testing.T) {
	sessionFixture := storetest.New(t)

	t.Setenv("LYCAON_LLM_MOCK", "1")
	ctx := context.Background()

	reg := project.NewSQLRegistry(sessionFixture.DB())
	p, err := reg.Create(ctx, project.CreateParams{
		Roots: []project.AttachRootParams{{Path: t.TempDir()}},
	})
	testutil.FailErr(t, "create project", err)
	if stringsTrim := p.Name; stringsTrim == "" {
		t.Fatal("expected folder-backed project to have a name")
	}

	store := sessionFixture
	mock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: ".*", Text: "ignored"},
	}})
	mgr := NewHost(store, Models{Client: mock, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetProjectRegistry(reg)

	sess, err := sessionFixture.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: p.ID, Posture: api.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create session", err)

	mgr.Chats.Naming.ProjectFromPrompt(ctx, sess, "Rename me from prompt")

	got, err := reg.Get(ctx, p.ID)
	testutil.FailErr(t, "get project", err)
	if got.Name != p.Name {
		t.Fatalf("project name = %q want %q (prompt must not rename non-draft)", got.Name, p.Name)
	}
}

type blockingNamingLLM struct {
	entered chan struct{}
	release chan struct{}
	text    string
}

func (b *blockingNamingLLM) Complete(ctx context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return &modelcall.Completion{Content: b.text}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *blockingNamingLLM) Stream(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return nil, nil
}

func (*blockingNamingLLM) ID() string { return "naming" }

func (*blockingNamingLLM) Models() []modelcall.ModelInfo {
	return []modelcall.ModelInfo{{ID: "naming-model"}}
}

func (*blockingNamingLLM) Profile() providerprofile.Profile { return providerprofile.Profile{} }

func TestKickPromptCurationDoesNotBlockOnNaming(t *testing.T) {
	sessionFixture := storetest.New(t)

	t.Setenv("LYCAON_LLM_MOCK", "")
	ctx := context.Background()

	reg := project.NewSQLRegistry(sessionFixture.DB())
	p, err := reg.Create(ctx, project.CreateParams{Draft: true, Name: "Named project"})
	testutil.FailErr(t, "create project", err)

	sessionStore := sessionFixture
	blocker := &blockingNamingLLM{
		entered: make(chan struct{}, 2),
		release: make(chan struct{}),
		text:    "Background title",
	}
	providers := &llm.Registry{}
	providers.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
	testutil.FailErr(t, "register naming provider", providers.Register(blocker))
	svc := &llm.Service{
		Registry: providers,
		Policy: policytest.New(t, llm.ModelPolicy{
			Lite: llm.ModelRef{ProviderID: blocker.ID(), Model: "naming-model"},
		}),
		Utility: llm.NewUtilityPlane(),
	}
	mgr := NewHost(sessionStore, Models{Client: blocker, Provider: svc, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetProjectRegistry(reg)
	t.Cleanup(func() {
		select {
		case <-blocker.release:
		default:
			close(blocker.release)
		}
	})

	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: p.ID, Posture: api.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create session", err)

	returned := make(chan struct{})
	go func() {
		mgr.Runner.Curation.Kick(ctx, sess, "Build a CLI todo tracker with SQLite persistence")
		close(returned)
	}()

	select {
	case <-returned:
	case <-t.Context().Done():
		t.Fatal("kickPromptCuration blocked on naming LLM")
	}

	namingFinished := make(chan struct{})
	go func() {
		mgr.Runner.Curation.Wait(t.Context())
		close(namingFinished)
	}()
	select {
	case <-blocker.entered:
	case <-namingFinished:
		t.Fatal("naming work finished without entering the provider")
	case <-t.Context().Done():
		t.Fatal("naming LLM never started")
	}

	got, err := sessionStore.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get session mid-name", err)
	if got.Title != "" {
		t.Fatalf("title set before naming finished: %q", got.Title)
	}

	mgr.Runner.Curation.Kick(ctx, sess, "A different follow-up request")
	_, err = mgr.Chats.Naming.SetTitle(ctx, sess.ID, "User rename")
	testutil.FailErr(t, "rename during inference", err)
	close(blocker.release)
	select {
	case <-namingFinished:
	case <-t.Context().Done():
		t.Fatal("naming work did not finish after provider release")
	}

	got, err = sessionStore.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get session after name", err)
	if got.Title != "User rename" || len(blocker.entered) != 0 {
		t.Fatalf("title after rename = %q, additional calls = %d", got.Title, len(blocker.entered))
	}
}

func TestCurationSharesLocalCoordinator(t *testing.T) {
	ctx := context.Background()
	registry := &llm.Registry{}
	testutil.FailErr(t, "register ollama", registry.Register(ollamaprovider.New("ollama-1", "http://localhost:11434/v1", "", nil)))
	policy := policytest.New(t, llm.ModelPolicy{
		Coordinator: llm.ModelRef{ProviderID: "ollama-1", Model: "gemma4:e2b"},
		Lite:        llm.ModelRef{ProviderID: "ollama-1", Model: "gemma4:e2b"},
	})
	mgr := NewHost(storetest.New(t, testdbseed.DefaultProjectID), Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.Runner.Curation.SetModelSources(policy, registry)

	if !mgr.Runner.Curation.SharesCoordinatorCapacity(ctx, &api.Session{ProviderID: "ollama-1"}) {
		t.Fatal("shared single-flight coordinator and lite must defer curation")
	}
	if mgr.Runner.Curation.SharesCoordinatorCapacity(ctx, &api.Session{ProviderID: "together-ai-1"}) {
		t.Fatal("a hosted session override must not defer curation")
	}
	mgr.Runner.Curation.SetModelSources(nil, nil)
	if mgr.Runner.Curation.SharesCoordinatorCapacity(ctx, &api.Session{ProviderID: "ollama-1"}) {
		t.Fatal("no service must not defer curation")
	}
}

func TestWorkflowRequestCurationPreservesManualTitlesAndExcludesWorkers(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	sessionStore := storetest.New(t, "project-1")
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "project-1")
	testutil.FailErr(t, "create root chat", err)
	_, err = mgr.Chats.Naming.SetTitle(t.Context(), parent.ID, "Manual orchard title")
	testutil.FailErr(t, "set manual title", err)
	child, err := sessionStore.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "researcher"})
	testutil.FailErr(t, "create worker", err)
	before, err := sessionStore.Sessions.Get(t.Context(), child.ID)
	testutil.FailErr(t, "get worker title", err)
	mgr.Runner.Curation.AcceptedWorkflowRequest(t.Context(), parent.ID, "A different workflow request")
	mgr.Runner.Curation.AcceptedWorkflowRequest(t.Context(), child.ID, "A worker request")
	mgr.Runner.Curation.AcceptedWorkflowRequest(t.Context(), "missing-session", "A missing request")
	mgr.Runner.Curation.Wait(t.Context())
	got, err := sessionStore.Sessions.Get(t.Context(), parent.ID)
	testutil.FailErr(t, "get root title", err)
	if got.Title != "Manual orchard title" {
		t.Fatalf("manual title changed to %q", got.Title)
	}
	worker, err := sessionStore.Sessions.Get(t.Context(), child.ID)
	testutil.FailErr(t, "get worker after curation", err)
	if worker.Title != before.Title {
		t.Fatalf("worker title changed from %q to %q", before.Title, worker.Title)
	}
}

func TestAcceptedWorkflowRequestCurationSurvivesInitiatingTurnCancellation(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	sessionStore := storetest.New(t, "project-1")
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "project-1")
	testutil.FailErr(t, "create chat", err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	text := "Review the orchard irrigation choices"
	mgr.Runner.Curation.AcceptedWorkflowRequest(ctx, sess.ID, text)
	mgr.Runner.Curation.Wait(t.Context())
	got, err := sessionStore.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "get named chat", err)
	if got.Title != naming.NameSession(t.Context(), nil, text) {
		t.Fatalf("accepted workflow title = %q", got.Title)
	}
}

func TestEngineShutdownCancelsAndDrainsDetachedNaming(t *testing.T) {
	sessionFixture := storetest.New(t)

	t.Setenv("LYCAON_LLM_MOCK", "")
	ctx := t.Context()
	reg := project.NewSQLRegistry(sessionFixture.DB())
	p, err := reg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create project", err)
	sessionStore := sessionFixture
	blocker := &blockingNamingLLM{entered: make(chan struct{}, 2), release: make(chan struct{}), text: "Should never publish"}
	providers := &llm.Registry{}
	providers.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
	testutil.FailErr(t, "register naming provider", providers.Register(blocker))
	svc := &llm.Service{Registry: providers, Policy: policytest.New(t, llm.ModelPolicy{Lite: llm.ModelRef{ProviderID: blocker.ID(), Model: "naming-model"}}), Utility: llm.NewUtilityPlane()}
	mgr := NewHost(sessionStore, Models{Client: blocker, Provider: svc, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetProjectRegistry(reg)
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: p.ID, Posture: api.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create session", err)
	mgr.Runner.Curation.Kick(ctx, sess, "Build a CLI todo tracker with SQLite persistence")
	namingFinished := make(chan struct{})
	go func() {
		mgr.Runner.Curation.Wait(t.Context())
		close(namingFinished)
	}()
	select {
	case <-blocker.entered:
	case <-namingFinished:
		t.Fatal("detached naming finished without entering the provider")
	case <-t.Context().Done():
		t.Fatal("detached naming did not start")
	}
	mgr.BeginEngineShutdown()
	testutil.FailErr(t, "drain engine naming", mgr.WaitForEngineShutdown(ctx))
	got, err := sessionStore.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read settled session", err)
	if got.Title != "" {
		t.Fatalf("cancelled naming published title %q", got.Title)
	}
	epochAfterShutdown := mgr.Runner.Curation.Epoch()
	mgr.Runner.Curation.Kick(ctx, sess, "Another request after shutdown")
	if gotEpoch := mgr.Runner.Curation.Epoch(); gotEpoch != epochAfterShutdown {
		t.Fatalf("curation epoch advanced after shutdown: got %d want %d", gotEpoch, epochAfterShutdown)
	}
	close(blocker.release)
	mgr.Runner.Curation.Wait(ctx)
	select {
	case <-blocker.entered:
		t.Fatal("naming admitted after shutdown")
	default:
	}
}
