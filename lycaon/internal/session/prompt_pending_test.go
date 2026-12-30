package session

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type escalatedGrounding struct{}

func (escalatedGrounding) IsEscalated(string) bool { return true }

func (escalatedGrounding) AfterPrompt(context.Context, string, []string) error { return nil }

func (escalatedGrounding) Reset(string) {}

func lastSessionEvent(t *testing.T, published []api.SessionEvent) api.SessionEvent {
	t.Helper()
	if len(published) == 0 {
		t.Fatal("no session event was published")
	}
	return published[len(published)-1]
}

// observePendingPrompts wires a publisher that reads session state from mgr.
func observePendingPrompts(t *testing.T, mgr *Host, st *store.Repositories) (*api.Session, func() []api.SessionEvent) {
	t.Helper()
	hub := events.NewMemoryHub()
	publisher := &events.Publisher{Hub: hub, SessionState: mgr.Runner.SubmissionState}
	mgr.SetEventPublisher(publisher)
	outbox := eventoutbox.New(st.DB(), hub)
	t.Cleanup(func() { testutil.FailErr(t, "close session outbox", outbox.Close()) })
	st.SetEventOutbox(outbox, publisher)
	st.SetPromptPending(mgr.Runner.SubmissionState)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	ch, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe to session events", err)
	t.Cleanup(unsubscribe)
	var revision uint64
	return sess, func() []api.SessionEvent {
		t.Helper()
		testutil.FailErr(t, "deliver session records", outbox.Wait(t.Context()))
		hub.FlushDebounced()
		var applied []api.SessionEvent
		for {
			select {
			case envelope := <-ch:
				if envelope.Topic != api.EventTopicSession || envelope.Scope.SessionID != sess.ID {
					continue
				}
				if envelope.EntityRevision == 0 {
					t.Fatal("session event has no revision")
				}
				// Den ignores older snapshots that arrive after a newer revision.
				if envelope.EntityRevision < revision {
					continue
				}
				revision = envelope.EntityRevision
				var event api.SessionEvent
				testutil.FailErr(t, "decode session event", json.Unmarshal(envelope.Data, &event))
				applied = append(applied, event)
			default:
				return applied
			}
		}
	}
}

func TestIdleBoundaryBetweenPromptTurnsStatesTheWaitingPrompt(t *testing.T) {
	ctx := t.Context()
	mgr, st := newTestManager(t)
	sess, sessionEvents := observePendingPrompts(t, mgr, st)

	// Attachments keep the first prompt out of the draft; the second waits behind it.
	firstInput := promptinput.Input{TurnKind: turnkind.User, ContentParts: []api.MessageContentPart{{
		Content: "first", Origin: api.MessageOriginUser,
		Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
	}}}
	first, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "first", firstInput)
	testutil.FailErr(t, "admit first", err)
	second, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "second", promptinput.Input{TurnKind: turnkind.User, Text: "second"})
	testutil.FailErr(t, "admit second", err)
	pending, err := mgr.Runner.SubmissionState.PromptPending(ctx, sess.ID)
	testutil.FailErr(t, "read admitted prompts", err)
	if !pending {
		t.Fatal("admitted prompts pend before any turn begins")
	}
	_, err = mgr.Submissions.RunPromptSubmission(ctx, first.ID)
	testutil.FailErr(t, "run both prompts", err)

	var boundaries []api.SessionEvent
	for _, event := range sessionEvents() {
		if event.Status == api.SessionStatusIdle && event.IdleDisposition != "" {
			boundaries = append(boundaries, event)
		}
	}
	if len(boundaries) != 2 {
		t.Fatalf("idle boundaries = %+v, want one per turn", boundaries)
	}
	if !boundaries[0].PromptPending {
		t.Fatal("the first turn's idle boundary must state the prompt waiting to run next")
	}
	if boundaries[1].PromptPending {
		t.Fatal("the last turn's idle boundary leaves no prompt pending")
	}
	for _, id := range []string{first.ID, second.ID} {
		if mgr.Runner.SubmissionState.Started(id) {
			t.Fatalf("closed receipt %s is still tracked as begun", id)
		}
	}
}

func TestPromptRefusedBeforeItsTurnStopsPending(t *testing.T) {
	ctx := t.Context()
	mgr, st := newTestManager(t)
	sess, sessionEvents := observePendingPrompts(t, mgr, st)
	mgr.SetGroundingHook(escalatedGrounding{})

	in := promptinput.Input{TurnKind: turnkind.User, Text: "Continue."}
	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), in, in)
	testutil.FailErr(t, "admit prompt", err)
	if _, err := mgr.Submissions.RunPromptSubmission(ctx, row.ID); !errors.Is(err, guidance.ErrGroundingEscalated) {
		t.Fatalf("run error = %v, want grounding escalation before the turn", err)
	}

	published := sessionEvents()
	if last := lastSessionEvent(t, published); last.PromptPending || last.Status != api.SessionStatusIdle || last.IdleDisposition != "" {
		t.Fatalf("session events = %+v, want an idle update with no prompt pending and no turn boundary", published)
	}
	pending, err := mgr.Runner.SubmissionState.PromptPending(ctx, sess.ID)
	testutil.FailErr(t, "read refused prompt", err)
	if pending {
		t.Fatal("a refused prompt no longer pends")
	}
}

func TestPromptStopsPendingWhenItsTurnBegins(t *testing.T) {
	ctx := t.Context()
	mgr, st := newTestManager(t)
	sess, sessionEvents := observePendingPrompts(t, mgr, st)
	mgr.Coordinator.Model.LLM = failingTurnClient{&failure.ProviderEmptyCompletionError{ProviderID: "fixture"}}

	in := promptinput.Input{TurnKind: turnkind.User, Text: "Continue."}
	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), in, in)
	testutil.FailErr(t, "admit prompt", err)
	if _, err := mgr.Submissions.RunPromptSubmission(ctx, row.ID); err == nil {
		t.Fatal("run succeeded, want the provider failure inside the turn")
	}

	published := sessionEvents()
	var sawBusy, sawBoundary bool
	for i, event := range published {
		if event.PromptPending {
			t.Fatalf("event %d = %+v: a prompt whose turn began no longer pends", i, event)
		}
		switch {
		case event.Status == api.SessionStatusBusy:
			if sawBoundary {
				t.Fatalf("turn became busy after its idle boundary: %+v", published)
			}
			sawBusy = true
		case event.Status == api.SessionStatusIdle && event.IdleDisposition != "":
			if sawBoundary {
				t.Fatalf("duplicate turn idle boundary: %+v", published)
			}
			sawBoundary = true
		}
	}
	if !sawBusy || !sawBoundary {
		t.Fatalf("session events = %+v, want busy and an idle boundary", published)
	}
	if mgr.Runner.SubmissionState.Started(row.ID) {
		t.Fatal("closed receipt is still tracked as begun")
	}
}

func TestAbandonedPromptFailsAndStopsPending(t *testing.T) {
	ctx := t.Context()
	mgr, st := newTestManager(t)
	sess, sessionEvents := observePendingPrompts(t, mgr, st)

	in := promptinput.Input{TurnKind: turnkind.User, Text: "Continue."}
	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), in, in)
	testutil.FailErr(t, "admit prompt", err)
	testutil.FailErr(t, "abandon submission", mgr.Submissions.AbandonPromptSubmission(ctx, row.ID, errors.New("attachments unavailable")))

	stored, err := st.Submissions.GetPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "read receipt", err)
	if stored.Status != store.PromptSubmissionFailed {
		t.Fatalf("receipt status = %s, want failed so recovery does not run it later", stored.Status)
	}
	published := sessionEvents()
	if len(published) != 1 || published[0].PromptPending {
		t.Fatalf("session events = %+v, want one update with no prompt pending", published)
	}

	// A receipt that is already terminal is left alone.
	testutil.FailErr(t, "abandon settled submission", mgr.Submissions.AbandonPromptSubmission(ctx, row.ID, errors.New("again")))
	if again := sessionEvents(); len(again) != 0 {
		t.Fatalf("session events = %+v, want none for a receipt that already closed", again)
	}
}

func TestDraftItemsPendUnlessHeldForEditing(t *testing.T) {
	ctx := t.Context()
	mgr, st := newTestManager(t)
	sess, sessionEvents := observePendingPrompts(t, mgr, st)

	in := promptinput.Input{TurnKind: turnkind.User, Text: "do this next"}
	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), in, in)
	testutil.FailErr(t, "admit prompt", err)
	dispatch := mgr.Submissions.DispatchLock(sess.ID)
	dispatch.Lock()
	defer dispatch.Unlock()
	if _, err := mgr.Submissions.RunPromptSubmission(ctx, row.ID); err != nil {
		t.Fatalf("route to the next-turn draft: %v", err)
	}
	if last := lastSessionEvent(t, sessionEvents()); !last.PromptPending {
		t.Fatalf("routed update = %+v, want an unheld draft item pending", last)
	}

	draft, err := mgr.Chats.Drafts.SetHold(ctx, sess.ID, mgr.Chats.Drafts.Snapshot(sess.ID).Revision, true)
	testutil.FailErr(t, "hold draft", err)
	if last := lastSessionEvent(t, sessionEvents()); last.PromptPending {
		t.Fatalf("held update = %+v, want a held draft item to wait on the person", last)
	}

	if _, err := mgr.Chats.Drafts.Send(ctx, sess.ID, draft.Revision); err != nil {
		t.Fatalf("reserve the held item: %v", err)
	}
	if last := lastSessionEvent(t, sessionEvents()); !last.PromptPending {
		t.Fatalf("send update = %+v, want the reserved item pending again", last)
	}
}

func TestQueuedPromptDispatchesWhenRoundCompletesAfterTurnEndCheck(t *testing.T) {
	ctx := context.Background()
	mgr, st := newTestManager(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	dir := t.TempDir()
	testdbseed.BindSessionWorkspace(t, st.DB(), sess.ID, dir)
	workers := &queueRoundWorkerQueue{jobs: []api.WorkerTask{{
		ID: "job-1", ParentSessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: dir, Status: api.WorkerStatusRunning,
	}}}
	mgr.SetWorkerQueue(workers, nil, nil)

	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "second", promptinput.Input{TurnKind: turnkind.User, Text: "second of two"})
	testutil.FailErr(t, "admit prompt", err)
	_, err = mgr.Submissions.RunPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "dispatch check with open round", err)
	waiting, err := mgr.Submissions.GetPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "get waiting receipt", err)
	if waiting.Status != store.PromptSubmissionQueued {
		t.Fatalf("receipt status = %s, want queued while the worker cycle runs", waiting.Status)
	}

	workers.jobs[0].Status = api.WorkerStatusComplete
	mgr.Runner.Coordinator.CoordinatorLoop().Nudges.DrainPending(ctx, sess.ID)
	mgr.Coordinator.WaitForTurns(ctx)

	closed, err := mgr.Submissions.GetPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "get drained receipt", err)
	if closed.Status != store.PromptSubmissionComplete {
		t.Fatalf("receipt status = %s, want complete once the round completes", closed.Status)
	}
	if draft := mgr.Resources.Queue.Snapshot(sess.ID); len(draft.QueueItems) != 0 {
		t.Fatalf("draft retained items after round-end drain: %+v", draft.QueueItems)
	}

	// A later quiescence finds nothing queued and does not replay the turn.
	mgr.Runner.Coordinator.CoordinatorLoop().Nudges.DrainPending(ctx, sess.ID)
	mgr.Coordinator.WaitForTurns(ctx)
	msgs, err := mgr.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages", err)
	userTurns := 0
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleUser && msg.Content == "second of two" {
			userTurns++
		}
	}
	if userTurns != 1 {
		t.Fatalf("queued prompt dispatched %d times, want exactly once", userTurns)
	}
}

type gatedPromptPending struct {
	manager    *Host
	writerHeld chan struct{}
	queueHeld  chan struct{}
}

func (p *gatedPromptPending) PromptPendingAmong(sessionID string, ids []string) bool {
	close(p.writerHeld)
	<-p.queueHeld
	return p.manager.Runner.SubmissionState.PromptPendingAmong(sessionID, ids)
}

func TestQueuedReceiptClaimDoesNotDeadlockSessionSeenPublication(t *testing.T) {
	database := testdbfixture.Open(t, "queue-seen.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := store.NewSQL(database)
	st.SetEventOutbox(eventoutbox.New(database, events.NewMemoryHub()), &events.Publisher{})
	manager := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	execution, err := st.Turns.BeginTurn(t.Context(), store.TurnStart{
		SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
		SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.DB(), sess.ID, string(store.TurnOriginUser))},
	})
	testutil.FailErr(t, "begin turn", err)
	finished, err := st.Turns.FinishTurn(t.Context(), execution.Turn.ID, execution.Attempt.ID, store.TurnStatusComplete, "", "{}", "")
	testutil.FailErr(t, "finish turn", err)
	row, _, err := manager.Submissions.AdmitPrompt(t.Context(), sess.ID, uuid.NewString(), "queued", promptinput.Input{TurnKind: turnkind.User, Text: "queued"})
	testutil.FailErr(t, "admit queued prompt", err)
	manager.Resources.Queue.AppendOrdered(sess.ID, row.ID, row.SubmittedBy, "queued", row.AdmissionSeq, row.CreatedAt, nil)
	pending := &gatedPromptPending{manager: manager, writerHeld: make(chan struct{}), queueHeld: make(chan struct{})}
	st.SetPromptPending(pending)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	seen := make(chan error, 1)
	go func() {
		seen <- st.Sessions.MarkSessionSeen(ctx, sess.ID, *finished.CompletedAt)
	}()
	select {
	case <-pending.writerHeld:
	case <-ctx.Done():
		t.Fatal("seen update never acquired writer")
	}
	_, taken, claimErr := manager.Resources.Queue.TakeNextTurn(sess.ID, func(items []api.QueueItem) error {
		close(pending.queueHeld)
		_, claimed, err := st.Submissions.ClaimPromptSubmission(ctx, items[0].ID)
		if err == nil && !claimed {
			t.Error("queued receipt was not claimed")
		}
		return err
	})
	testutil.FailErr(t, "claim queued receipt with seen writer active", claimErr)
	testutil.FailErr(t, "publish seen state during queue claim", <-seen)
	if !taken {
		t.Fatal("queue did not drain")
	}
}
