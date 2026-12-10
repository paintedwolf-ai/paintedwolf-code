package store

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestScreenedReplacementRetiresPreviousProjection(t *testing.T) {
	ctx := t.Context()
	st := openTurnSQLStore(t)
	database := st.DB().(*db.Store)
	st.SetEventOutbox(eventoutbox.New(database, nil), &events.Publisher{})
	testutil.FailErr(t, "initialize active storage", MigratePromptRecovery(ctx, database, db.DataDir(database)))
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	const marker = "geraniumreviewcontrol"
	msg := userMessage("protected-projection", marker)
	testutil.FailErr(t, "append control", st.Transcript.AppendMessages(ctx, sess.ID, msg))
	checkOwners := func(present bool) {
		t.Helper()
		for _, query := range []string{
			"SELECT COUNT(*) FROM messages WHERE instr(content,?)>0",
			"SELECT COUNT(*) FROM event_outbox WHERE instr(data_json,?)>0",
			"SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?",
			"SELECT COUNT(*) FROM evidence_index WHERE instr(snippet,?)>0",
			"SELECT COUNT(*) FROM evidence_fts WHERE evidence_fts MATCH ?",
		} {
			var n int
			testutil.FailErr(t, "query projected owner", database.QueryRowContext(ctx, query, marker).Scan(&n))
			if (n > 0) != present {
				t.Fatalf("unexpected presence in %s", query)
			}
		}
	}
	checkOwners(true)
	msg.Content = "replacement"
	_, err = st.Transcript.ReplaceScreenedMessage(ctx, sess.ID, msg.ID, msg)
	testutil.FailErr(t, "replace protected projection", err)
	checkOwners(false)
	var events int
	testutil.FailErr(t, "read screened events", database.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_outbox
		WHERE topic=? AND session_id=? AND json_extract(data_json,'$.message.content')=? AND
		json_extract(data_json,'$.seq')=json_extract(data_json,'$.message.seq')`, api.EventTopicMessage, sess.ID, msg.Content).Scan(&events))
	if events != 2 {
		t.Fatal("pending append and patch must retain their sequence and screened row")
	}
	complete, err := database.TruncateWAL(ctx)
	testutil.FailErr(t, "retire earlier frames", err)
	if !complete {
		t.Fatal("fixture retained a WAL reader")
	}
	path := filepath.Join(db.DataDir(database), "turns.db")
	for _, owner := range []string{path, path + "-wal"} {
		raw, err := os.ReadFile(owner)
		testutil.FailErr(t, "read active database", err)
		if bytes.Contains(raw, []byte(marker)) {
			t.Fatalf("retained retired content in %s", filepath.Base(owner))
		}
	}
}

func TestScreenedReplacementCannotOverwriteNewerMessage(t *testing.T) {
	ctx := t.Context()
	st := openTurnSQLStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	msg := userMessage("opening", "first version")
	testutil.FailErr(t, "append opening", st.Transcript.AppendMessages(ctx, sess.ID, msg))
	first, err := st.Transcript.GetMessage(ctx, sess.ID, msg.ID)
	testutil.FailErr(t, "capture opening version", err)
	newer := first
	newer.Content = "newer version"
	newer, err = st.Transcript.UpdateMessage(ctx, sess.ID, msg.ID, newer)
	testutil.FailErr(t, "change the opening", err)

	first.Content = "stale protected version"
	ignored, err := st.Transcript.ReplaceScreenedMessageIfCurrent(ctx, sess.ID, msg.ID, first)
	testutil.FailErr(t, "apply stale screen result", err)
	got, err := st.Transcript.GetMessage(ctx, sess.ID, msg.ID)
	testutil.FailErr(t, "read the newer opening", err)
	if ignored.ID != "" || got.Seq != newer.Seq || got.Content != newer.Content {
		t.Fatal("a stale screen result overwrote the newer opening")
	}
	got.Content = "current protected version"
	applied, err := st.Transcript.ReplaceScreenedMessageIfCurrent(ctx, sess.ID, msg.ID, got)
	testutil.FailErr(t, "apply current screen result", err)
	if applied.ID != msg.ID || applied.Seq <= got.Seq || applied.Content != got.Content {
		t.Fatal("the current screen result was not committed")
	}
}
