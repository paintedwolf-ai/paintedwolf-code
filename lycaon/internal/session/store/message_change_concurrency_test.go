package store

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMessageChangeKeepsTheRowAnotherWriterCommitted(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "sessions.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	outbox := eventoutbox.New(database, events.NewMemoryHub())
	st := NewSQL(database)
	st.SetEventOutbox(outbox, &events.Publisher{})
	chat, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	const messageID = "result"
	testutil.FailErr(t, "append message", st.Transcript.AppendMessages(ctx, chat.ID, api.Message{
		ID: messageID, Role: api.MessageRoleTool, Content: "`a.go`", Visibility: api.MessageVisibilityInternal,
		ToolResult: &api.ToolResult{ToolCallID: "call", Tool: "command", Content: "`a.go`"},
	}))

	var want api.Message
	contended := NewSQL(testdbfixture.BeforeWrite(database, func() {
		testutil.FailErr(t, "write live text", st.Transcript.PatchLiveProjection(ctx, chat.ID, messageID, "`b.go`", []api.ToolCall{{ID: "call", Name: "find"}}))
		want, err = st.Transcript.GetMessage(ctx, chat.ID, messageID)
		testutil.FailErr(t, "read message between the changes", err)
	}))
	contended.SetEventOutbox(outbox, &events.Publisher{})
	_, _, err = contended.Transcript.ChangeMessage(ctx, chat.ID, messageID, func(m *api.Message) (bool, error) {
		m.EvidenceHandles = []string{"evidence"}
		return true, nil
	})
	testutil.FailErr(t, "change message", err)

	got, err := st.Transcript.GetMessage(ctx, chat.ID, messageID)
	testutil.FailErr(t, "read changed message", err)
	want.EvidenceHandles, want.Seq = []string{"evidence"}, got.Seq
	assertSameMessage(t, "stored message", got, want)
	var raw string
	testutil.FailErr(t, "read last message event", database.QueryRowContext(ctx,
		"SELECT data_json FROM event_outbox WHERE topic = ? ORDER BY id DESC LIMIT 1", api.EventTopicMessage).Scan(&raw))
	var event api.MessageEvent
	testutil.FailErr(t, "decode message event", json.Unmarshal([]byte(raw), &event))
	observed, err := observedRowWithOrigin(ctx, st.core.queries, chat.ID, got, nil)
	testutil.FailErr(t, "project stored message", err)
	assertSameMessage(t, "message event", event.Message, observed)
}

func assertSameMessage(t *testing.T, what string, got, want api.Message) {
	t.Helper()
	gotJSON, err := json.Marshal(got)
	testutil.FailErr(t, "encode "+what, err)
	wantJSON, err := json.Marshal(want)
	testutil.FailErr(t, "encode expected "+what, err)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("%s =\n%s\nwant\n%s", what, gotJSON, wantJSON)
	}
}
