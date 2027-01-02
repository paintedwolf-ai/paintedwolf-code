package chats

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSetModePublishesRootLifecycleAndRejectsWorkerChanges(t *testing.T) {
	ctx := t.Context()
	sessions := storetest.New(t, testdbseed.DefaultProjectID)
	hub := events.NewMemoryHub()
	publisher := &events.Publisher{Hub: hub}
	outbox := eventoutbox.New(sessions.DB(), hub)
	sessions.SetEventOutbox(outbox, publisher)
	ask := api.SessionModeAsk
	root, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{Mode: &ask}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create Ask chat", err)
	worker, err := sessions.Sessions.CreateChild(ctx, root, api.SpawnChildRequest{AgentType: "repo-researcher"})
	testutil.FailErr(t, "create worker chat", err)
	_, err = sessions.Turns.BeginTurn(ctx, store.TurnStart{SessionID: root.ID, ProjectID: root.ProjectID, Origin: store.TurnOriginUser, SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, sessions.DB(), root.ID, string(store.TurnOriginUser))}})
	testutil.FailErr(t, "begin Ask turn", err)
	testutil.FailErr(t, "deliver setup events", outbox.Wait(ctx))
	hub.FlushDebounced()

	stream, unsubscribe, err := hub.Subscribe(ctx, events.Subscription{Project: root.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe to chat updates", err)
	defer unsubscribe()
	service := New(sessions.Sessions, nil, nil, nil, Lifecycle{})
	service.SetPublisher(publisher)

	if _, err := service.SetMode(ctx, worker.ID, api.SessionModeAgent); !errors.Is(err, ErrWorkerChildLifecycle) {
		t.Fatalf("worker mode change = %v, want %v", err, ErrWorkerChildLifecycle)
	}
	updated, err := service.SetMode(ctx, " "+root.ID+" ", api.SessionModeAgent)
	testutil.FailErr(t, "upgrade chat to Agent", err)
	if updated.Mode != api.SessionModeAgent || !updated.Started {
		t.Fatalf("updated chat mode = %q, started = %v", updated.Mode, updated.Started)
	}
	if _, err := service.SetMode(ctx, root.ID, ask); !errors.Is(err, store.ErrSessionModeLocked) {
		t.Fatalf("started Agent chat change = %v, want %v", err, store.ErrSessionModeLocked)
	}
	testutil.FailErr(t, "deliver chat mode update", outbox.Wait(ctx))
	hub.FlushDebounced()
	envelope := testutil.Receive(t, "chat mode update", stream)
	var event api.SessionEvent
	testutil.FailErr(t, "decode chat mode update", json.Unmarshal(envelope.Data, &event))
	if envelope.Topic != api.EventTopicSession || event.ID != root.ID || event.Action != api.SessionEventActionUpdated ||
		event.Mode != api.SessionModeAgent || event.Started == nil || !*event.Started {
		t.Fatalf("unexpected chat mode update on %q: %+v", envelope.Topic, event)
	}
}

func TestDeleteKeepsHealthyWorkerChatsAndAllowsDamagedWorkerCleanup(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "chats.db")
	testdbseed.InsertSession(t, database, "coordinator", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "unrelated", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, database, "worker", "coordinator")
	records := workerrecords.New(database)
	coordinator := workerrecords.Actor{SessionID: "coordinator", Role: workerrecords.RoleCoordinator, PrincipalID: "coordinator"}
	created, err := records.CreateWorker(ctx, coordinator, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "scout", AgentType: "repo-researcher", ScopeMode: workerrecords.ScopeRead, ChildSessionID: "worker",
	})
	testutil.FailErr(t, "create the chat's worker", err)
	sessions := store.NewSQL(database)
	service := New(sessions.Sessions, &promptstate.MutexRegistry{}, nil, nil, Lifecycle{})

	if err := service.Delete(ctx, "worker"); !errors.Is(err, ErrWorkerChildLifecycle) {
		t.Fatalf("healthy worker deletion = %v, want %v", err, ErrWorkerChildLifecycle)
	}
	_, err = database.ExecContext(ctx, "DROP TRIGGER sessions_lineage_immutable")
	testutil.FailErr(t, "allow damaged worker fixture", err)
	_, err = database.ExecContext(ctx, "UPDATE sessions SET root_session_id = 'unrelated' WHERE id = 'worker'")
	testutil.FailErr(t, "damage worker lineage", err)

	// A round that has not ended still uses the chat.
	_, err = database.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-1', ?, 'coordinator', 'worker', 'repo-researcher', 'pending', 'p', 'b', '2026-01-01T00:00:00Z')`, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "queue a job", err)
	_, err = records.AdmitRound(ctx, coordinator, workerrecords.Op{ID: "admit"}, created.WorkerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit a round", err)
	if err := service.Delete(ctx, "worker"); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("deletion under an unsettled round = %v, want %v", err, ErrSessionBusy)
	}
	_, err = db.New(database).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{SettledAt: db.NullString("2026-01-01T00:01:00Z"), JobID: "job-1"})
	testutil.FailErr(t, "settle the round", err)

	testutil.FailErr(t, "delete damaged worker chat", service.Delete(ctx, "worker"))
	if w, err := records.Worker(ctx, coordinator, created.WorkerID); err != nil || w.ClosedReason != workerrecords.CloseChatDeleted {
		t.Fatalf("worker of the deleted chat = %+v, %v, want it closed for the deletion", w, err)
	}
	if _, err := sessions.Sessions.Get(ctx, "worker"); !errors.Is(err, store.ErrSessionNotFound) {
		t.Fatalf("deleted worker lookup = %v, want %v", err, store.ErrSessionNotFound)
	}
	for _, root := range []string{"coordinator", "unrelated"} {
		_, err := sessions.Sessions.Get(ctx, root)
		testutil.FailErr(t, "retain root chat "+root, err)
	}
}
