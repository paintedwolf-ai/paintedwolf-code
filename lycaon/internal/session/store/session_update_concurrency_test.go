package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// sessionWriter changes one field of a chat through one of the store's writers.
type sessionWriter struct {
	name  string
	field string
	write func(context.Context, *Repositories, PendingCompactionEnrichment, string) error
	want  func(*api.Session)
}

func sessionWriters() []sessionWriter {
	archivedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	update := func(field string, change func(*api.Session)) sessionWriter {
		return sessionWriter{name: field, field: field, want: change,
			write: func(ctx context.Context, st *Repositories, _ PendingCompactionEnrichment, id string) error {
				return st.Sessions.UpdateSession(ctx, id, change)
			}}
	}
	busy := func(s *api.Session) { s.Status = api.SessionStatusBusy }
	compacted := func(s *api.Session) { s.CompactionGeneration = 1 }
	return []sessionWriter{
		{name: "posture", field: "posture",
			want: func(s *api.Session) { s.Posture = api.SessionPostureBuild },
			write: func(ctx context.Context, st *Repositories, _ PendingCompactionEnrichment, id string) error {
				tx, err := st.DB().BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if err := st.Sessions.SetPostureTx(ctx, tx, id, api.SessionPostureBuild); err != nil {
					return err
				}
				return tx.Commit()
			}},
		{name: "title", field: "title",
			want: func(s *api.Session) { s.Title = "Named chat" },
			write: func(ctx context.Context, st *Repositories, _ PendingCompactionEnrichment, id string) error {
				_, err := st.Sessions.UpdateTitleIfUnset(ctx, id, "Named chat")
				return err
			}},
		{name: "status", field: "status", want: busy,
			write: func(ctx context.Context, st *Repositories, _ PendingCompactionEnrichment, id string) error {
				return st.Sessions.SetSessionStatus(ctx, id, api.SessionStatusBusy)
			}},
		{name: "status event", field: "status", want: busy,
			write: func(ctx context.Context, st *Repositories, _ PendingCompactionEnrichment, id string) error {
				return st.Sessions.SetSessionStatusEvent(ctx, id, api.SessionStatusBusy, nil)
			}},
		{name: "status with related state", field: "status", want: busy,
			write: func(ctx context.Context, st *Repositories, _ PendingCompactionEnrichment, id string) error {
				return st.Sessions.UpdateSessionWith(ctx, id, busy, func(*sql.Tx) error { return nil })
			}},
		{name: "compaction", field: "compaction", want: compacted,
			write: func(ctx context.Context, st *Repositories, staged PendingCompactionEnrichment, id string) error {
				return st.Compaction.PutCompactionView(ctx, id, CompactionView{
					Generation: 1, CoveredThroughOrd: staged.CoveredThroughOrd, CoveredThroughID: staged.CoveredThroughID,
					SourceSeq: staged.SourceSeq, Messages: staged.Messages,
				})
			}},
		{name: "staged compaction", field: "compaction", want: compacted,
			write: func(ctx context.Context, st *Repositories, staged PendingCompactionEnrichment, id string) error {
				_, err := st.Compaction.PromotePendingCompactionEnrichment(ctx, id, staged)
				return err
			}},
		update("model", func(s *api.Session) { s.ProviderID, s.Model = "provider", "model" }),
		update("agent type", func(s *api.Session) { s.AgentType = "implementer" }),
		update("archive", func(s *api.Session) { s.ArchivedAt = &archivedAt }),
	}
}

func TestSessionWritersKeepEachOthersFields(t *testing.T) {
	for _, first := range sessionWriters() {
		for _, second := range sessionWriters() {
			if first.field == second.field {
				continue
			}
			t.Run(first.name+" before "+second.name, func(t *testing.T) {
				assertBothChangesKept(t, first, second)
			})
		}
	}
}

func assertBothChangesKept(t *testing.T, first, second sessionWriter) {
	t.Helper()
	ctx := t.Context()
	database := testdbfixture.Open(t, "sessions.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	outbox := eventoutbox.New(database, events.NewMemoryHub())
	st := NewSQL(database)
	st.SetEventOutbox(outbox, &events.Publisher{})
	chat, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	testutil.FailErr(t, "append message", st.Transcript.AppendMessages(ctx, chat.ID,
		api.Message{ID: "answer", Role: api.MessageRoleAssistant, Content: "answer"}))
	messages, err := st.Transcript.GetMessages(ctx, chat.ID)
	testutil.FailErr(t, "read messages", err)
	staged := PendingCompactionEnrichment{
		EpisodeID: "episode", ChunkRevision: 1,
		CoveredThroughOrd: messages[0].Ord, CoveredThroughID: messages[0].ID, SourceSeq: messages[0].Seq,
		Messages: []api.Message{{ID: "summary", Role: api.MessageRoleAssistant, Content: "summary"}},
	}
	if ok, err := st.Compaction.StagePendingCompactionEnrichment(ctx, chat.ID, staged); err != nil || !ok {
		t.Fatalf("stage compaction: staged = %v, err = %v", ok, err)
	}
	want, err := st.Sessions.Get(ctx, chat.ID)
	testutil.FailErr(t, "read created chat", err)
	first.want(want)
	second.want(want)

	contended := NewSQL(testdbfixture.BeforeWrite(database, func() {
		testutil.FailErr(t, "write "+first.name, first.write(ctx, st, staged, chat.ID))
	}))
	contended.SetEventOutbox(outbox, &events.Publisher{})
	testutil.FailErr(t, "write "+second.name, second.write(ctx, contended, staged, chat.ID))

	got, err := st.Sessions.Get(ctx, chat.ID)
	testutil.FailErr(t, "read chat", err)
	want.UpdatedAt = got.UpdatedAt
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("chat = %+v, want %+v", got, want)
	}
	var raw string
	testutil.FailErr(t, "read last chat event", database.QueryRowContext(ctx,
		"SELECT data_json FROM event_outbox WHERE topic = ? ORDER BY id DESC LIMIT 1", api.EventTopicSession).Scan(&raw))
	var event api.SessionEvent
	testutil.FailErr(t, "decode chat event", json.Unmarshal([]byte(raw), &event))
	if event.Title != got.Title || event.Status != got.Status {
		t.Fatalf("event = %q %q, stored chat = %q %q", event.Title, event.Status, got.Title, got.Status)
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
