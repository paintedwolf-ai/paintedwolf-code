package store

import (
	"context"
	"reflect"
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

	for _, column := range messageJSONColumns {
		var written bool
		query := "SELECT " + column.name + "_json IS NOT NULL FROM messages WHERE session_id = ? AND id = ?"
		testutil.FailErr(t, column.name, sqlDB.QueryRowContext(ctx, query, sess.ID, replacement.ID).Scan(&written))
		if written != column.updatable {
			t.Errorf("%s written = %v, declared updatable = %v", column.name, written, column.updatable)
		}
	}
}
