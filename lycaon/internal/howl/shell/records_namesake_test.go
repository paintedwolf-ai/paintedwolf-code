package shell

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

const attachRecords = "ATTACH 'records.db' AS records; "

// Names of records relations stay free in root and TEMP databases. What such a
// table may do depends on what it holds, not on what it is called.
func TestATableNamedLikeARecordRelationIsTheUsersOwn(t *testing.T) {
	for _, c := range []struct{ name, create, table, sql, want string }{
		{"saved", "CREATE TABLE messages(id INT, body TEXT)", "messages", "SELECT body FROM messages ORDER BY id", "one\nchanged\n"},
		{"saved, qualified", "CREATE TABLE messages(id INT, body TEXT)", "main.messages", "SELECT body FROM main.messages ORDER BY id", "one\nchanged\n"},
		{"temp", "CREATE TEMP TABLE messages(id INT, body TEXT)", "messages", "SELECT body FROM temp.messages ORDER BY id", "one\nchanged\n"},
		{"unread columns", "CREATE TABLE messages(id INT, body TEXT)", "messages", "SELECT count(*) FROM messages", "2\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())
			_, out, err := runSQL(t, b, nil, "own", "root.db", attachRecords+c.create+
				"; INSERT INTO "+c.table+" VALUES(1,'one'),(2,'two')"+
				"; UPDATE "+c.table+" SET body='changed' WHERE id=2"+
				"; CREATE TABLE notes AS SELECT body FROM "+c.table+
				"; "+c.sql+"; DROP TABLE "+c.table+"; SELECT count(*) FROM notes")
			if err != nil || out != c.want+"2\n" {
				t.Fatalf("own table: out=%q err=%v, want %q", out, err, c.want+"2\n")
			}
		})
	}
}

func TestATableNamedLikeARecordRelationDoesNotHideACopy(t *testing.T) {
	for name, sql := range map[string]string{
		"relation beside a saved table": "CREATE TABLE messages(body); INSERT INTO messages SELECT body FROM records.messages",
		"copy held in a TEMP table":     "CREATE TEMP TABLE messages AS SELECT body FROM records.messages; CREATE TABLE notes AS SELECT body FROM messages",
	} {
		t.Run(name, func(t *testing.T) {
			b := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())
			if _, _, err := runSQL(t, b, nil, "copy", "root.db", attachRecords+sql); Kind(err) != RecordsCopyRefused {
				t.Fatalf("kind=%q err=%v, want %q", Kind(err), err, RecordsCopyRefused)
			}
		})
	}
}

func TestReachOfATableNamedLikeARecordRelation(t *testing.T) {
	b := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())
	b.reach = &recordrelations.Reach{Kinds: map[recordrelations.Kind]bool{recordrelations.RootKind: true}, CommandExecution: true}
	for _, sql := range []string{"SELECT count(*) FROM messages", "SELECT body FROM messages", "PRAGMA table_info(messages)"} {
		if _, out, err := runSQL(t, b, nil, "withheld", "root.db", attachRecords+sql); Kind(err) != RecordsNotAvailable {
			t.Errorf("%s: out=%q err=%v, want %q", sql, out, err, RecordsNotAvailable)
		}
	}
	_, _, err := runSQL(t, b, nil, "create", "root.db", "CREATE TABLE messages(body TEXT); INSERT INTO messages VALUES('own')")
	testutil.FailErr(t, "create own table", err)
	for _, sql := range []string{"SELECT body FROM messages", "SELECT body FROM main.messages"} {
		if _, out, err := runSQL(t, b, nil, "own", "root.db", attachRecords+sql); err != nil || out != "own\n" {
			t.Errorf("%s: out=%q err=%v, want the reader's own row", sql, out, err)
		}
	}
	if _, _, err := runSQL(t, b, nil, "relation", "root.db", attachRecords+"SELECT body FROM records.messages"); Kind(err) != RecordsNotAvailable {
		t.Errorf("records.messages: %v, want %q", err, RecordsNotAvailable)
	}
}

// peerBroker offers a second folder's database beside the fixture's own.
type peerBroker struct{ own, peer *copyFixtureBroker }

func (b peerBroker) Open(ctx context.Context, operand string, readonly bool) (*Lease, error) {
	if operand == "peer.db" {
		return b.peer.Open(ctx, "root.db", readonly)
	}
	return b.own.Open(ctx, operand, readonly)
}

func (b peerBroker) Guard(_ context.Context, _ []string, fn func() error) error { return fn() }

// An unqualified name means the first database that holds it, in the order
// SQLite looks: a table of an attached folder comes before a relation attached
// after it, and behind one attached before.
func TestATableOfAnAttachedFolderNamedLikeARecordRelation(t *testing.T) {
	b := peerBroker{newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders()), newCopyFixtureBroker(t, "root-B", "rec-actor-1", copyTestReaders())}
	_, _, err := runSQL(t, b.peer, nil, "create", "root.db", "CREATE TABLE messages(body TEXT); INSERT INTO messages VALUES('own'),('own')")
	testutil.FailErr(t, "create the folder's own table", err)
	const attachPeer, copyCount = "ATTACH 'peer.db' AS peer; ", "CREATE TABLE notes AS SELECT count(*) AS n FROM messages; SELECT n FROM notes"
	if _, out, err := runSQL(t, b, nil, "own", "root.db", attachPeer+attachRecords+copyCount); err != nil || out != "2\n" {
		t.Errorf("folder first: out=%q err=%v, want the folder's two rows", out, err)
	}
	if _, _, err := runSQL(t, b, nil, "relation", "root.db", attachRecords+attachPeer+"CREATE TABLE copied AS SELECT count(*) AS n FROM messages"); Kind(err) != RecordsCopyRefused {
		t.Errorf("records first: kind=%q err=%v, want %q", Kind(err), err, RecordsCopyRefused)
	}
}
