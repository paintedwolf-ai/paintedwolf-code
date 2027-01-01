package findings_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/findings/findingstest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A finding and its event commit together, and both carry the revision the
// digest reports.
func TestAppendCommitsFindingWithItsEvent(t *testing.T) {
	ctx := t.Context()
	const session = "append-event"
	database := testdbfixture.Open(t, "append-event.db")
	testdbseed.InsertSession(t, database, session, testdbseed.DefaultProjectID)
	store := findingstest.Over(database, findings.NewSQLStore(database))
	store.SetEventOutbox(eventoutbox.New(database, events.NewMemoryHub()))

	_, err := database.ExecContext(ctx, `CREATE TRIGGER refuse_events BEFORE INSERT ON event_outbox BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	testutil.FailErr(t, "refuse events", err)
	if appended, err := store.Append(ctx, session, "coordinator", "note", "", ""); appended || err == nil {
		t.Fatalf("append without its event = (%v, %v), want an error", appended, err)
	}
	if rows := listFindings(t, store, session, 10); len(rows) != 0 {
		t.Fatalf("append without its event kept %d findings", len(rows))
	}

	_, err = database.ExecContext(ctx, `DROP TRIGGER refuse_events`)
	testutil.FailErr(t, "accept events", err)
	for _, summary := range []string{"note", "note", "second note"} {
		appendFinding(t, store, session, "coordinator", summary, "")
	}
	rows := listFindings(t, store, session, 10)
	var announced int
	var newest uint64
	err = database.QueryRowContext(ctx, `SELECT COUNT(*), MAX(entity_revision) FROM event_outbox WHERE topic = ?`, api.EventTopicFindings).Scan(&announced, &newest)
	testutil.FailErr(t, "read events", err)
	if digest := findings.BuildDigestFromRows(rows); len(rows) != 2 || announced != 2 || newest == 0 || digest.Revision != newest {
		t.Fatalf("findings = %d, events = %d, event revision = %d, digest revision = %d", len(rows), announced, newest, digest.Revision)
	}
}
