package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Replacing a message rewrites exactly the JSON columns the codec declares
// updatable; the others keep what the message was created with.
func TestUpdateMessageWritesTheDeclaredUpdatableColumns(t *testing.T) {
	ctx := context.Background()
	sqlDB := testdbfixture.Open(t, "update-columns.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	s := NewSQL(sqlDB)
	sess, err := s.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	created := api.Message{Role: api.MessageRoleAssistant, Content: "created"}
	testutil.FailErr(t, "append", s.Transcript.AppendMessages(ctx, sess.ID, created))
	stored, err := s.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read", err)

	replacement := stored[0]
	for _, column := range messageJSONColumns {
		fill(reflect.ValueOf(column.field(&replacement)).Elem(), 0)
	}
	_, err = replaceMessage(ctx, s.Transcript, sess.ID, replacement.ID, replacement)
	testutil.FailErr(t, "update", err)

	after, err := s.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read updated message", err)
	if len(after) != 1 {
		t.Fatalf("messages after update = %d, want 1", len(after))
	}
	for _, column := range messageJSONColumns {
		var written bool
		query := "SELECT " + column.name + "_json IS NOT NULL FROM messages WHERE session_id = ? AND id = ?"
		testutil.FailErr(t, column.name, sqlDB.QueryRowContext(ctx, query, sess.ID, replacement.ID).Scan(&written))
		if written != column.updatable {
			t.Errorf("%s written = %v, declared updatable = %v", column.name, written, column.updatable)
		}
		// Compared as JSON: an absent list is stored as an empty one.
		got, err := json.Marshal(column.field(&after[0]))
		testutil.FailErr(t, "marshal stored "+column.name, err)
		source := &stored[0]
		if column.updatable {
			source = &replacement
		}
		want, err := json.Marshal(column.field(source))
		testutil.FailErr(t, "marshal expected "+column.name, err)
		if string(got) != string(want) {
			t.Errorf("%s after update (updatable = %v):\n got %s\nwant %s", column.name, column.updatable, got, want)
		}
	}
}

// A change keeps the stored text of a column that cannot be read, unless it
// would replace it, which is refused. Withholding a secret also reaches that
// text and never fails on it.
func TestAChangeKeepsColumnsItCannotRead(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "unreadable-columns.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	s := NewSQL(database)
	chat, err := s.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	const unreadable, secret = `"from another version: orchard"`, "orchard"
	read := func(id, column string) (content, stored string) {
		query := "SELECT content, " + column + "_json FROM messages WHERE id = ?"
		testutil.FailErr(t, "read row", database.QueryRowContext(ctx, query, id).Scan(&content, &stored))
		return content, stored
	}
	says := func(content string) MessageChange {
		return func(m *api.Message) (bool, error) { m.Content = content; return true, nil }
	}
	for _, column := range messageJSONColumns {
		t.Run(column.name, func(t *testing.T) {
			id := "message-" + column.name
			testutil.FailErr(t, "append", s.Transcript.AppendMessages(ctx, chat.ID, api.Message{ID: id, Role: api.MessageRoleAssistant, Content: "before"}))
			_, err := database.ExecContext(ctx, "UPDATE messages SET "+column.name+"_json = ? WHERE id = ?", unreadable, id)
			testutil.FailErr(t, "spoil column", err)

			_, _, err = s.Transcript.ChangeMessage(ctx, chat.ID, id, says("after"))
			testutil.FailErr(t, "change another field", err)
			if content, stored := read(id, column.name); content != "after" || stored != unreadable {
				t.Fatalf("row = %q, %q; want the change beside the stored text", content, stored)
			}
			replace := func(m *api.Message) (bool, error) {
				m.Content = "replaced"
				fill(reflect.ValueOf(column.field(m)).Elem(), 0)
				return true, nil
			}
			refused := func(err error) {
				t.Helper()
				if content, stored := read(id, column.name); !errors.Is(err, ErrMessageColumnUnreadable) || content != "after" || stored != unreadable {
					t.Fatalf("replacement = %v, row %q, %q; want it refused and the row unchanged", err, content, stored)
				}
			}
			if column.updatable {
				_, _, err = s.Transcript.ChangeMessage(ctx, chat.ID, id, replace)
				refused(err)
				if column.name != hostSecretRedactionColumn {
					_, _, err = s.Transcript.RescreenMessage(ctx, chat.ID, id, replace)
					refused(err)
				}
			}

			release := SetMessageRedactor(func(_ context.Context, m api.Message) (api.Message, bool) { return m, false },
				func(context.Context) func(string) string {
					return func(text string) string { return strings.ReplaceAll(text, secret, "withheld") }
				})
			defer release()
			_, _, err = s.Transcript.RescreenMessage(ctx, chat.ID, id, says("screened"))
			testutil.FailErr(t, "rescreen", err)
			if content, stored := read(id, column.name); content != "screened" || column.updatable && strings.Contains(stored, secret) {
				t.Fatalf("row after screening = %q, %q", content, stored)
			}
			if column.name == hostSecretRedactionColumn {
				_, _, err = s.Transcript.RescreenMessage(ctx, chat.ID, id, replace)
				testutil.FailErr(t, "record what was withheld", err)
			}
		})
	}
}
