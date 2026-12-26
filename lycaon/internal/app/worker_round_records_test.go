package app

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

func TestWorkerRoundRecordsPreserveStoredRounds(t *testing.T) {
	t.Run("one and several messages", func(t *testing.T) {
		f := newBoundWorkerFixture(t)
		f.message(t, f.first, "another", "second instruction")
		checkRoundRecords(t, f.database, "sess-coord")
	})
	t.Run("settled rounds without messages", func(t *testing.T) {
		f := newOverlayFixture(t)
		checkRoundRecords(t, f.sqlDB, "sess-coord")
	})
	t.Run("upgraded worker history", func(t *testing.T) {
		original, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "1.0.1", "store.db"))
		testutil.FailErr(t, "read released store", err)
		path := filepath.Join(t.TempDir(), "store.db")
		testutil.FailErr(t, "copy released store", os.WriteFile(path, original, 0o600))
		testutil.FailErr(t, "upgrade worker history", db.UpgradeStaged(t.Context(), path))
		reader, err := db.OpenReadOnly(t.Context(), path)
		testutil.FailErr(t, "open upgraded store", err)
		defer func() { _ = reader.Close() }()
		var parent string
		testutil.FailErr(t, "find released worker", reader.QueryRowContext(t.Context(),
			"SELECT parent_session_id FROM worker_jobs WHERE parent_session_id IS NOT NULL LIMIT 1").Scan(&parent))
		checkRoundRecords(t, reader, parent)
	})
}

func checkRoundRecords(t *testing.T, database db.Handle, session string) {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), `SELECT r.worker_id, r.ordinal, r.created_at, count(m.seq)
		FROM worker_rounds r JOIN workers w ON w.id = r.worker_id
		LEFT JOIN worker_messages m ON m.worker_id = r.worker_id AND m.round_ordinal = r.ordinal
		WHERE w.session_id = ? GROUP BY r.worker_id, r.ordinal ORDER BY r.worker_id, r.ordinal`, session)
	testutil.FailErr(t, "read stored rounds", err)
	defer func() { _ = rows.Close() }()
	var want []string
	for rows.Next() {
		var id, created string
		var round, count int
		testutil.FailErr(t, "read round", rows.Scan(&id, &round, &created, &count))
		if count != 0 {
			created = ""
		}
		want = append(want, fmt.Sprintf("%s|%d|%d|%d|%d|%d|%s", id, round, max(1, count), count, count, count, created))
	}
	testutil.FailErr(t, "finish stored rounds", rows.Err())
	readers := &recordrelations.Readers{}
	source := appWorkerRosterSource{rootSession: session, records: workerrecords.New(database)}
	coordinationrecords.Bind(readers, coordinationrecords.Deps{RootSessionID: session, Workers: source})
	got := queryRecords(t, openAppRecords(t, readers, nil), `SELECT worker_id, round, count(*), count(seq), count(from_actor), count(text),
		CASE WHEN count(seq) = 0 THEN min(created_at) ELSE '' END
		FROM worker_rounds GROUP BY worker_id, round ORDER BY worker_id, round`)
	if len(want) == 0 || !slices.Equal(got, want) {
		t.Fatalf("queried worker rounds %q, want stored history %q", got, want)
	}
}

func TestWorkerMessageBetweenRoundsKeepsItsIdentity(t *testing.T) {
	f := newOverlayFixture(t)
	actor := workerrecords.Actor{SessionID: "sess-child-1", Role: workerrecords.RoleWorker, PrincipalID: f.first}
	message, err := f.records.AppendMessage(t.Context(), actor, workerrecords.Op{ID: "after-settlement"}, f.first,
		workerrecords.MessageSpec{Body: "after settlement"})
	testutil.FailErr(t, "append message after settlement", err)
	readers := &recordrelations.Readers{}
	source := appWorkerRosterSource{rootSession: "sess-coord", records: f.records}
	coordinationrecords.Bind(readers, coordinationrecords.Deps{RootSessionID: "sess-coord", Workers: source})
	got := queryRecords(t, openAppRecords(t, readers, nil), `SELECT worker_id, seq, from_actor, text, agent_type, scope_mode
		FROM worker_rounds WHERE round IS NULL AND settled IS NULL AND changed IS NULL
		AND overlay_id IS NULL AND result_handle IS NULL`)
	want := fmt.Sprintf("%s|%d|%s|after settlement|implementer|%s", f.first, message.Seq, actor.Role, workerrecords.ScopeWrite)
	if !slices.Equal(got, []string{want}) {
		t.Fatalf("messages without a round: %q, want %q", got, want)
	}
}
