package store

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// messageWriter changes one field of a message through one of the store's writers.
type messageWriter struct {
	name  string
	field string
	// silent writers leave the event to the operation that called them.
	silent bool
	write  func(ctx context.Context, st *Repositories, sessionID string) error
	want   func(*api.Message)
}

const changedMessageID = "result"

func messageWriters() []messageWriter {
	calls := []api.ToolCall{{ID: "call", Name: "find"}}
	refs := []api.NavigationReference{{Mention: "a.go", Path: "a.go", ProjectID: testdbseed.DefaultProjectID, ID: "ref-0", Syntax: "code", Status: api.NavigationPending}}
	view := api.ViewContext{Editors: []api.ViewEditor{}, Diffs: []api.ViewPath{}, Findings: []api.ViewFinding{}}
	decision := &api.CheckpointDecisionMeta{CheckpointID: "checkpoint", Kind: "tool_approval", Status: "approved", Tool: "command"}
	decide := func(m *api.Message) {
		result := *m.ToolResult
		result.CheckpointDecision = decision
		m.ToolResult = &result
	}
	changeOf := func(change func(*api.Message)) MessageChange {
		return func(m *api.Message) (bool, error) { change(m); return true, nil }
	}
	handles := func(m *api.Message) { m.EvidenceHandles = []string{"evidence"} }
	show := func(m *api.Message) { m.Visibility = api.MessageVisibilityTranscript }
	screened := func(m *api.Message) {
		m.HostSecretRedaction = api.NewHostSecretRedactionMeta([]api.RedactedSpan{{
			Field: "content", Length: 1, Kind: api.RedactionKindSecret, Source: api.RedactionSourceRememberedMatch,
		}})
	}
	return []messageWriter{
		{name: "approval decision", field: "decision", silent: true, want: decide,
			write: func(ctx context.Context, st *Repositories, sessionID string) error {
				msg, err := st.Transcript.GetMessage(ctx, sessionID, changedMessageID)
				if err != nil {
					return err
				}
				decide(&msg)
				raw, err := json.Marshal(msg.ToolResult)
				if err != nil {
					return err
				}
				return st.core.queries.UpdateMessageToolResult(ctx, db.UpdateMessageToolResultParams{
					ToolResultJson: db.NullString(string(raw)), ID: changedMessageID, SessionID: sessionID,
				})
			}},
		{name: "live text", field: "tool calls", silent: true,
			want: func(m *api.Message) { m.ToolCalls = calls },
			write: func(ctx context.Context, st *Repositories, sessionID string) error {
				return st.Transcript.PatchLiveProjection(ctx, sessionID, changedMessageID, "`a.go`", calls)
			}},
		{name: "references", field: "references",
			want: func(m *api.Message) { m.NavigationRefs = refs },
			write: func(ctx context.Context, st *Repositories, sessionID string) error {
				msg, err := st.Transcript.GetMessage(ctx, sessionID, changedMessageID)
				if err != nil {
					return err
				}
				_, err = st.Transcript.PatchMessageNavigation(ctx, sessionID, changedMessageID, NavigationContentHash(msg.Content), msg.NavigationRefs, refs)
				return err
			}},
		{name: "view", field: "view",
			want: func(m *api.Message) { m.SourceContext = withView(*m, view) },
			write: func(ctx context.Context, st *Repositories, sessionID string) error {
				_, err := st.Transcript.PatchMessageViewContext(ctx, sessionID, changedMessageID, view)
				return err
			}},
		{name: "change", field: "evidence", want: handles,
			write: func(ctx context.Context, st *Repositories, sessionID string) error {
				_, _, err := st.Transcript.ChangeMessage(ctx, sessionID, changedMessageID, changeOf(handles))
				return err
			}},
		{name: "promotion", field: "visibility", want: show,
			write: func(ctx context.Context, st *Repositories, sessionID string) error {
				_, _, err := st.Transcript.PromoteMessageIfCurrent(ctx, sessionID, changedMessageID, changeOf(show), PromotionVersionGuard{})
				return err
			}},
		{name: "screening", field: "redaction", want: screened,
			write: func(ctx context.Context, st *Repositories, sessionID string) error {
				_, _, err := st.Transcript.RescreenMessage(ctx, sessionID, changedMessageID, changeOf(screened))
				return err
			}},
	}
}

func TestMessageWritersKeepEachOthersFields(t *testing.T) {
	for _, first := range messageWriters() {
		for _, second := range messageWriters() {
			if first.field == second.field {
				continue
			}
			t.Run(first.name+" before "+second.name, func(t *testing.T) {
				assertBothMessageChangesKept(t, first, second)
			})
		}
	}
}

func assertBothMessageChangesKept(t *testing.T, first, second messageWriter) {
	t.Helper()
	ctx := t.Context()
	database := testdbfixture.Open(t, "sessions.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	outbox := eventoutbox.New(database, events.NewMemoryHub())
	st := NewSQL(database)
	st.SetEventOutbox(outbox, &events.Publisher{})
	chat, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	testutil.FailErr(t, "append message", st.Transcript.AppendMessages(ctx, chat.ID, api.Message{
		ID: changedMessageID, Role: api.MessageRoleTool, Content: "`a.go`", Visibility: api.MessageVisibilityInternal,
		ToolResult: &api.ToolResult{ToolCallID: "call", Tool: "command", Content: "`a.go`"},
	}))
	want, err := st.Transcript.GetMessage(ctx, chat.ID, changedMessageID)
	testutil.FailErr(t, "read message", err)
	first.want(&want)
	second.want(&want)

	contended := NewSQL(testdbfixture.BeforeWrite(database, func() {
		testutil.FailErr(t, "write "+first.name, first.write(ctx, st, chat.ID))
	}))
	contended.SetEventOutbox(outbox, &events.Publisher{})
	testutil.FailErr(t, "write "+second.name, second.write(ctx, contended, chat.ID))

	got, err := st.Transcript.GetMessage(ctx, chat.ID, changedMessageID)
	testutil.FailErr(t, "read changed message", err)
	want.Seq = got.Seq
	assertSameMessage(t, "stored message", got, want)
	if second.silent {
		return
	}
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
