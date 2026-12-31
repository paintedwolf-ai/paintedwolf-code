package session

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestALiveDraftIsStampedAndSettlesThroughTheOutbox(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "live-projection.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())

	hub := events.NewMemoryHub()
	outbox := eventoutbox.New(sqlDB, hub)
	outbox.Start(t.Context())
	t.Cleanup(func() { _ = outbox.Close() })

	st := store.NewSQL(sqlDB)
	st.SetEventOutbox(outbox, &events.Publisher{})
	pub := &events.Publisher{Hub: hub}
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetEventPublisher(pub)

	ctx := context.Background()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	waitOutboxEmpty(t, sqlDB)

	ch, unsub, err := hub.Subscribe(ctx, events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	t.Cleanup(unsub)

	msgID := "live-draft-1"
	mgr.Runner.Transcript.Streams.CacheComposing(sess.ID, msgID, 16)
	testutil.FailErr(t, "append placeholder", mgr.Runner.Transcript.Append(ctx, sess.ID, api.Message{
		ID:          msgID,
		Role:        api.MessageRoleAssistant,
		DraftStatus: api.DraftStatusLive,
		Visibility:  api.MessageVisibilityInternal,
		CreatedAt:   time.Now().UTC(),
	}))
	waitOutboxEmpty(t, sqlDB)
	var appended api.MessageEvent
	for appended.Message.ID != msgID {
		envelope := testutil.Receive(t, "live append", ch)
		if envelope.Topic == api.EventTopicMessage {
			testutil.FailErr(t, "decode live append", json.Unmarshal(envelope.Data, &appended))
		}
	}
	if appended.Message.Status != api.MessageLiveStatusStreaming || appended.Message.ComposingTokens != 16 {
		t.Fatalf("outboxed append must identify the live stream: %+v", appended.Message)
	}

	mgr.Runner.Transcript.Streams.Finish(sess.ID)
	testutil.FailErr(t, "settle", mgr.Runner.Transcript.Update(ctx, sess.ID, msgID, api.Message{
		ID:         msgID,
		Role:       api.MessageRoleAssistant,
		Content:    "the answer",
		Visibility: api.MessageVisibilityTranscript,
	}))
	waitOutboxEmpty(t, sqlDB)
	var settledEvt api.MessageEvent
	for settledEvt.Message.ID != msgID || settledEvt.Op != api.MessageChangePatch {
		envelope := testutil.Receive(t, "settled patch", ch)
		if envelope.Topic == api.EventTopicMessage {
			testutil.FailErr(t, "decode settled patch", json.Unmarshal(envelope.Data, &settledEvt))
		}
	}
	if settledEvt.Message.Visibility != api.MessageVisibilityTranscript || settledEvt.Message.Content != "the answer" || settledEvt.Message.Seq != 2 {
		t.Fatalf("settled patch mismatch: %+v", settledEvt.Message)
	}
}

func collectMessageOps(t *testing.T, ch <-chan api.EventEnvelope) map[api.MessageChangeOp]int {
	t.Helper()
	got := map[api.MessageChangeOp]int{}
	for {
		select {
		case env := <-ch:
			if env.Topic != api.EventTopicMessage {
				continue
			}
			var ev api.MessageEvent
			if err := json.Unmarshal(env.Data, &ev); err != nil {
				testutil.FailErr(t, "decode message event", err)
			}
			got[ev.Op]++
		default:
			return got
		}
	}
}

func waitOutboxEmpty(t *testing.T, database db.Handle) {
	t.Helper()
	testutil.WaitFor(t, "the event outbox drains", func() bool {
		var count int
		err := database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM event_outbox").Scan(&count)
		return err == nil && count == 0
	})
}

func TestAttachSkillReadRootsPrefersMachine(t *testing.T) {
	tctx := &tools.ToolContext{}
	(&toolcontext.Service{}).AttachSkillReadRoots(context.Background(), nil, "", inject.Machine{
		ProfileID: "coordinator",
		ReadRoots: []string{"/skills/a", "/skills/b"},
	}, tctx)
	if len(tctx.Files.ReadRoots) != 2 || tctx.Files.ReadRoots[0] != "/skills/a" || tctx.Files.ReadRoots[1] != "/skills/b" {
		t.Fatalf("ReadRoots = %v", tctx.Files.ReadRoots)
	}
}

func TestCompileMachineZeroSession(t *testing.T) {
	var mgr *profiles.Service
	if got, err := mgr.CompileMachine(context.Background(), nil, "coordinator"); err != nil || got.Compiled() {
		t.Fatalf("nil compile = %+v", got)
	}
}

type occupancyTurnClient struct {
	modelcall.LLMClient
	contexts []context.Context
}

func (c *occupancyTurnClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	c.contexts = append(c.contexts, ctx)
	return c.LLMClient.Stream(ctx, req)
}

func TestAdmittedTurnCarriesUtilityOccupancyToProvider(t *testing.T) {
	mgr, st := newTestManager(t)
	client := &occupancyTurnClient{LLMClient: mgr.Coordinator.Model.LLM}
	mgr.Coordinator.Model.LLM = client
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create admitted session", err)
	_, err = mgr.Submissions.Prompt(t.Context(), sess.ID, "Continue the investigation.")
	testutil.FailErr(t, "execute admitted prompt", err)
	if len(client.contexts) == 0 {
		t.Fatal("admitted prompt never reached the mock provider")
	}
	for _, ctx := range client.contexts {
		identity := curationctx.SessionFrom(ctx)
		if !curationctx.LaneOccupied(ctx) || identity.SessionID != sess.ID || identity.ProjectID != sess.ProjectID {
			t.Fatalf("provider context lost admitted utility occupancy or identity: occupied=%v identity=%+v", curationctx.LaneOccupied(ctx), identity)
		}
	}
	if curationctx.LaneOccupied(t.Context()) || curationctx.SessionFrom(t.Context()).SessionID != "" {
		t.Fatal("turn occupancy escaped into the caller's context")
	}
}

const messageStorageSecret = "ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3"

func TestUpdateMessageReappliesStorageRedaction(t *testing.T) {
	ctx := context.Background()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.Runner.Transcript.SetRedactor(redactMessageStorageFixture)
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	placeholder := api.Message{ID: "assistant-1", Role: api.MessageRoleAssistant}
	testutil.FailErr(t, "append placeholder", mgr.Runner.Transcript.Append(ctx, sess.ID, placeholder))
	raw := placeholder
	raw.ToolCalls = []api.ToolCall{{
		ID: "call-write", Name: "write",
		Args: map[string]any{"content": "TOKEN=" + messageStorageSecret},
	}}
	testutil.FailErr(t, "update assistant tool call", mgr.Runner.Transcript.Update(ctx, sess.ID, raw.ID, raw))

	messages, err := sessionStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read messages", err)
	if len(messages) != 1 || len(messages[0].ToolCalls) != 1 {
		t.Fatalf("stored messages = %+v", messages)
	}
	content, _ := messages[0].ToolCalls[0].Args["content"].(string)
	if strings.Contains(content, messageStorageSecret) || !strings.Contains(content, "[REDACTED]") {
		t.Fatalf("stored tool-call content = %q", content)
	}
	if messages[0].HostSecretRedaction == nil || messages[0].HostSecretRedaction.Occurrences() != 1 {
		t.Fatalf("redaction provenance = %+v", messages[0].HostSecretRedaction)
	}
}

func redactMessageStorageFixture(_ context.Context, msg api.Message) (api.Message, bool) {
	out := msg
	changed := false
	if len(msg.ToolCalls) > 0 {
		out.ToolCalls = append([]api.ToolCall(nil), msg.ToolCalls...)
		for i := range out.ToolCalls {
			out.ToolCalls[i].Args = make(map[string]any, len(msg.ToolCalls[i].Args))
			for key, value := range msg.ToolCalls[i].Args {
				if text, ok := value.(string); ok {
					redacted := strings.ReplaceAll(text, messageStorageSecret, "[REDACTED]")
					changed = changed || redacted != text
					value = redacted
				}
				out.ToolCalls[i].Args[key] = value
			}
		}
	}
	if changed {
		out.HostSecretRedaction = api.NewHostSecretRedactionMeta([]api.RedactedSpan{{Field: "content", Start: 0, Length: 10, Kind: api.RedactionKindSecret}})
	}
	return out, changed
}

// A phase the coordinator enters with its own tool call is taught on its next
// model call, even while another kick waits for the next turn start.
func TestPhaseGuidanceIsDeliveredOnTheNextModelCall(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}},
	}))
	mgr := NewHost(st, Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	oartest.InstallCloseoutPolicy(t, mgr)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	const phaseGuidance = "claims phase fixture"
	testutil.FailErr(t, "register phase fixture", engine.Register("kicks/coordinator-security-claims.md", phaseGuidance))
	mgr.SetPromptEngine(engine)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testdbseed.BindSessionWorkspace(t, st.DB(), sess.ID, t.TempDir())
	kicks := mgr.Coordinator.Runtime.Kicks()
	staged := anchor.InformRender(anchor.ComposeDone)
	kicks.QueueDeferred(sess.ID, staged)
	if got := kicks.TakePendingKickIDUnless(sess.ID, nil); got != staged {
		t.Fatalf("staged = %q", got)
	}
	kicks.QueueDeferredLatest(sess.ID, anchor.PhaseEntered.String(), "coordinator-security-claims")

	_, err = mgr.Submissions.Prompt(t.Context(), sess.ID, "continue")
	testutil.FailErr(t, "run prompt with queued phase guidance", err)

	req := rec.LastRequest()
	foundInRequest := false
	for _, m := range req.Messages {
		if strings.Contains(m.Content, phaseGuidance) {
			foundInRequest = true
			break
		}
	}
	if !foundInRequest {
		t.Fatalf("next model request did not contain phase guidance %q: %+v", phaseGuidance, req.Messages)
	}

	storedMsgs, err := st.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read persisted transcript", err)
	foundPersisted := false
	for _, m := range storedMsgs {
		if m.Content == phaseGuidance && m.Visibility == api.MessageVisibilityInternal {
			foundPersisted = true
			break
		}
	}
	if !foundPersisted {
		t.Fatalf("phase guidance was not persisted as internal transcript message: %+v", storedMsgs)
	}
	if again, err := mgr.Coordinator.Guidance.TakePhase(t.Context(), sess.ID); err != nil || len(again) != 0 {
		t.Fatalf("second take = %+v %v, want the guidance delivered once", again, err)
	}
	openings := 0
	for _, m := range storedMsgs {
		if m.HostSignalID == anchor.ComposeDone.String() && m.Content != phaseGuidance {
			openings++
		}
	}
	if got, ok := kicks.PeekPendingKickID(sess.ID); ok || openings != 1 {
		t.Fatalf("the kick staged for the turn start was delivered %d times, still pending %q: %+v", openings, got, storedMsgs)
	}
}
