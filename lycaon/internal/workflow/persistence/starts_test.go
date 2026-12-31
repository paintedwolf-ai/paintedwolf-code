package persistence_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestActivateStartRollsBackCancellationWhenInsertFails(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, sqlDB, "session-replace", testdbseed.DefaultProjectID)
	outbox := eventoutbox.New(sqlDB, nil)
	sessions := sessionstore.NewSQL(sqlDB)
	sessions.SetEventOutbox(outbox, &events.Publisher{})
	store := workflowpersistence.New(sqlDB)
	store.Transactions.SetEventOutbox(outbox)
	store.Transactions.SetSessionPersistence(sessions.Sessions, sessions.Transcript)
	ctx := context.Background()
	active := &api.WorkflowRun{
		SessionID: "session-replace", WorkflowID: "first", WorkflowVersion: "1.0.0",
		Status: api.WorkflowRunStatusRunning, CurrentPhase: "work",
	}
	testutil.FailErr(t, "CreateState", runstatetest.Start(ctx, store, active, "", nil))
	countOutbox := func() (n int) {
		testutil.FailErr(t, "count outbox events", sqlDB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM event_outbox WHERE session_id = ?`, active.SessionID).Scan(&n))
		return n
	}
	announced := countOutbox()
	replacement := &api.WorkflowRun{
		ID: active.ID, SessionID: active.SessionID, WorkflowID: "second", WorkflowVersion: "1.0.0",
		Status: api.WorkflowRunStatusRunning, CurrentPhase: "work",
	}
	mutation := runstate.StartMutation{Vars: map[string]any{}}
	if _, err := store.Starts.ActivateStart(ctx, "start-operation", "digest", active, replacement, mutation); err == nil || !strings.Contains(err.Error(), "UNIQUE constraint") {
		t.Fatalf("ActivateStart with a duplicate run id = %v, want the refused insert", err)
	}
	got, err := store.Runs.Get(ctx, active.ID)
	testutil.FailErr(t, "Get active", err)
	if got.Status != api.WorkflowRunStatusRunning || got.Revision != active.Revision {
		t.Fatalf("failed replacement changed active run: %+v", got)
	}
	outboxCount := countOutbox() - announced
	var cmdCount int
	testutil.FailErr(t, "count workflow commands", sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM workflow_commands WHERE operation_id = ?`, "start-operation").Scan(&cmdCount))
	if outboxCount != 0 || cmdCount != 0 {
		t.Fatalf("failed ActivateStart left side effects: outbox=%d commands=%d, want 0 and 0", outboxCount, cmdCount)
	}
}
func TestWorkflowStartReplaysExactReceiptAndMutationsOutboxState(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	const sessionID = "session-exact-start"
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	store := workflowpersistence.New(sqlDB)
	store.Transactions.SetEventOutbox(eventoutbox.New(sqlDB, nil))
	ctx := t.Context()
	run := &api.WorkflowRun{
		ID: "00000000-0000-4000-8000-000000000123", SessionID: sessionID,
		ProjectID: testdbseed.DefaultProjectID, WorkflowID: "plan", WorkflowVersion: "1",
		Status: api.WorkflowRunStatusRunning, CurrentPhase: "draft", Revision: 1,
	}
	_, err := store.Starts.ActivateStart(ctx, "operation-1", "digest-1", nil, run, runstate.StartMutation{Vars: map[string]any{}})
	testutil.FailErr(t, "ActivateStart", err)
	want := *run
	run.CurrentPhase = "review"
	run.UpdatedAt = time.Now().UTC()
	testutil.FailErr(t, "Update", runstatetest.Save(ctx, store, run))
	replayed, ok, err := store.Starts.ReplayStart(ctx, "operation-1", sessionID, "digest-1")
	testutil.FailErr(t, "ReplayStart", err)
	if !ok || !reflect.DeepEqual(replayed, &want) {
		t.Fatalf("ReplayStart = %+v ok=%v, want exact %+v", replayed, ok, &want)
	}
	var eventCount int
	testutil.FailErr(t, "count workflow outbox", sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM event_outbox WHERE topic = 'workflow' AND session_id = ?`, sessionID).Scan(&eventCount))
	if eventCount != 2 {
		t.Fatalf("workflow outbox count = %d, want one row per committed mutation", eventCount)
	}
}
