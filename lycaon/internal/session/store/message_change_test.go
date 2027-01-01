package store

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func withRow(msg api.Message) MessageChange {
	return func(current *api.Message) (bool, error) {
		*current = msg
		return true, nil
	}
}

func replaceMessage(ctx context.Context, transcript TranscriptRepository, sessionID, messageID string, msg api.Message) (api.Message, error) {
	stored, _, err := transcript.ChangeMessage(ctx, sessionID, messageID, withRow(msg))
	return stored, err
}

// Another transaction commits between the start of each write and its
// transaction. The row and its event hold both changes.
func TestMessageWritesKeepTheRowAnotherWriterCommitted(t *testing.T) {
	ctx := t.Context()
	const messageID = "result"
	refs := []api.NavigationReference{{Mention: "a.go", Path: "a.go", ProjectID: testdbseed.DefaultProjectID, ID: "ref-0", Syntax: "code", Status: api.NavigationPending}}
	view := api.ViewContext{Editors: []api.ViewEditor{}, Diffs: []api.ViewPath{}, Findings: []api.ViewFinding{}}
	for name, tc := range map[string]struct {
		write func(*Repositories, string) error
		apply func(*api.Message)
	}{
		"change": {
			write: func(st *Repositories, chat string) error {
				_, _, err := st.Transcript.ChangeMessage(ctx, chat, messageID, func(m *api.Message) (bool, error) {
					m.EvidenceHandles = []string{"evidence"}
					return true, nil
				})
				return err
			},
			apply: func(m *api.Message) { m.EvidenceHandles = []string{"evidence"} },
		},
		"references": {
			write: func(st *Repositories, chat string) error {
				_, err := st.Transcript.PatchMessageNavigation(ctx, chat, messageID, NavigationContentHash("`a.go`"), nil, refs)
				return err
			},
			apply: func(m *api.Message) { m.NavigationRefs = refs },
		},
		"view": {
			write: func(st *Repositories, chat string) error {
				_, err := st.Transcript.PatchMessageViewContext(ctx, chat, messageID, view)
				return err
			},
			apply: func(m *api.Message) { m.SourceContext = withView(*m, view) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			database := testdbfixture.Open(t, "sessions.db")
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
			outbox := eventoutbox.New(database, events.NewMemoryHub())
			st := NewSQL(database)
			st.SetEventOutbox(outbox, &events.Publisher{})
			chat, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create chat", err)
			testutil.FailErr(t, "append message", st.Transcript.AppendMessages(ctx, chat.ID, api.Message{
				ID: messageID, Role: api.MessageRoleTool, Content: "`a.go`",
				ToolResult: &api.ToolResult{ToolCallID: "call", Tool: "command", Content: "`a.go`"},
			}))
			var want api.Message
			contended := NewSQL(testdbfixture.BeforeWrite(database, func() {
				want, _, err = st.Transcript.ChangeMessage(ctx, chat.ID, messageID, func(m *api.Message) (bool, error) {
					result := *m.ToolResult
					result.FilesChanged = new(true)
					m.ToolResult = &result
					return true, nil
				})
				testutil.FailErr(t, "change message meanwhile", err)
			}))
			contended.SetEventOutbox(outbox, &events.Publisher{})
			testutil.FailErr(t, "write", tc.write(contended, chat.ID))

			got, err := st.Transcript.GetMessage(ctx, chat.ID, messageID)
			testutil.FailErr(t, "read changed message", err)
			tc.apply(&want)
			want.Seq = got.Seq
			assertSameMessage(t, "stored message", got, want)
			var raw string
			testutil.FailErr(t, "read last message event", database.QueryRowContext(ctx,
				"SELECT data_json FROM event_outbox WHERE topic = ? ORDER BY id DESC LIMIT 1", api.EventTopicMessage).Scan(&raw))
			var event api.MessageEvent
			testutil.FailErr(t, "decode message event", json.Unmarshal([]byte(raw), &event))
			observed, err := observedRowWithOrigin(ctx, st.core.queries, chat.ID, got, nil)
			testutil.FailErr(t, "project stored message", err)
			assertSameMessage(t, "message event", event.Message, observed)
		})
	}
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
