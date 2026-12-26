package store

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Status is written back with the whole row, so every other column has to be
// the one another transaction committed just before.
func TestStatusChangeKeepsTheRowAnotherWriterCommitted(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "sessions.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	outbox := eventoutbox.New(database, events.NewMemoryHub())
	st := NewSQL(database)
	chat, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	row := func() map[string]any {
		t.Helper()
		rows, err := database.QueryContext(ctx, "SELECT * FROM sessions WHERE id = ?", chat.ID)
		testutil.FailErr(t, "read chat row", err)
		defer func() { _ = rows.Close() }()
		columns, err := rows.Columns()
		testutil.FailErr(t, "read columns", err)
		values, into := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			into[i] = &values[i]
		}
		if !rows.Next() {
			t.Fatalf("chat row is missing: %v", rows.Err())
		}
		testutil.FailErr(t, "scan chat row", rows.Scan(into...))
		out := map[string]any{}
		for i, column := range columns {
			out[column] = values[i]
		}
		return out
	}

	created := row()
	var committed map[string]any
	contended := NewSQL(testdbfixture.BeforeWrite(database, func() {
		_, err := database.ExecContext(ctx, `UPDATE sessions SET posture = 'build', agent_type = 'implementer', provider_id = 'provider',
			model = 'model', title = 'Named chat', compaction_generation = 1, archived_at = created_at WHERE id = ?`, chat.ID)
		testutil.FailErr(t, "commit another change", err)
		committed = row()
	}))
	contended.SetEventOutbox(outbox, &events.Publisher{})
	testutil.FailErr(t, "store status", contended.Sessions.SetSessionStatus(ctx, chat.ID, api.SessionStatusBusy))
	if committed == nil || reflect.DeepEqual(created, committed) {
		t.Fatal("no other change was committed")
	}

	got := row()
	if got["status"] != string(api.SessionStatusBusy) {
		t.Fatalf("status = %v, want busy", got["status"])
	}
	for _, column := range []string{"status", "status_changed_at", "updated_at"} {
		committed[column] = got[column]
	}
	if !reflect.DeepEqual(got, committed) {
		t.Fatalf("chat row = %v, want %v", got, committed)
	}
	var raw string
	testutil.FailErr(t, "read last chat event", database.QueryRowContext(ctx,
		"SELECT data_json FROM event_outbox WHERE topic = ? ORDER BY id DESC LIMIT 1", api.EventTopicSession).Scan(&raw))
	var event api.SessionEvent
	testutil.FailErr(t, "decode chat event", json.Unmarshal([]byte(raw), &event))
	if event.Title != "Named chat" || event.Status != api.SessionStatusBusy {
		t.Fatalf("event = %q %q, want the stored title and status", event.Title, event.Status)
	}
}

func TestSessionStatusTransitionJudgesTheStoredStatus(t *testing.T) {
	for _, stored := range api.AllSessionStatusValues() {
		if !api.CanTransitionSessionStatus(api.SessionStatusPreparing, stored) {
			continue
		}
		for _, next := range api.AllSessionStatusValues() {
			t.Run(string(stored)+" to "+string(next), func(t *testing.T) {
				ctx := t.Context()
				database := testdbfixture.Open(t, "sessions.db")
				testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
				st := NewSQL(database)
				chat, err := st.Sessions.CreateWithStatus(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID, api.SessionStatusPreparing)
				testutil.FailErr(t, "create chat", err)
				contended := NewSQL(testdbfixture.BeforeWrite(database, func() {
					testutil.FailErr(t, "store status", st.Sessions.SetSessionStatus(ctx, chat.ID, stored))
				}))
				err = contended.Sessions.SetSessionStatus(ctx, chat.ID, next)
				if allowed := api.CanTransitionSessionStatus(stored, next); (err == nil) != allowed {
					t.Fatalf("status change error = %v, allowed = %v", err, allowed)
				}
			})
		}
	}
}
