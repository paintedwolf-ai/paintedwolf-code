package shell

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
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

// A statement that earns no credit names the folder whose database served the
// relation: the named one, or the first in SQLite's order that serves it. It makes
// no difference whether the statement reads a column.
func TestAnUncreditedReadNamesTheDatabaseThatServedIt(t *testing.T) {
	readers := copyTestReaders()
	readers.SourceChanges = func(context.Context, recordrelations.Request) ([]recordrelations.SourceChangesRow, []recordrelations.Incomplete, error) {
		return []recordrelations.SourceChangesRow{{Seq: 1, Path: "a.go", EffectKind: api.SourceChangeOpWrite}}, nil, nil
	}
	b := peerBroker{newCopyFixtureBroker(t, "root-A", "rec", readers), newCopyFixtureBroker(t, "root-B", "rec", readers)}
	for _, folder := range []*copyFixtureBroker{b.own, b.peer} {
		_, _, err := runSQL(t, folder, nil, "create", "root.db", "CREATE TABLE notes(n)")
		testutil.FailErr(t, "create "+folder.rootID, err)
	}
	// SQLite connects a stored database's relation on its first use, so whether
	// both folders serve it depends on the statements before.
	const attachPeer = "ATTACH 'peer.db' AS peer; "
	const bothUsed = attachPeer + "SELECT count(*) FROM main.source_changes; SELECT count(*) FROM peer.source_changes; "
	for _, c := range []struct{ name, first, attach, table, column, want string }{
		{"one folder", "root.db", "", "source_changes", "path", "root-A"},
		{"one folder, named", "root.db", "", "main.source_changes", "path", "root-A"},
		{"both serve it", "root.db", attachPeer, "source_changes", "path", "root-A"},
		{"both serve it, first named", "root.db", attachPeer, "main.source_changes", "path", "root-A"},
		{"both serve it, second named", "root.db", attachPeer, "peer.source_changes", "path", "root-B"},
		{"both used before", "root.db", bothUsed, "source_changes", "path", "root-A"},
		{"both used before, first named", "root.db", bothUsed, "main.source_changes", "path", "root-A"},
		{"both used before, second named", "root.db", bothUsed, "peer.source_changes", "path", "root-B"},
		{"the first serves it", "root.db", attachRecords, "source_changes", "path", "root-A"},
		{"the second serves it", "records.db", attachPeer, "source_changes", "path", "root-B"},
		{"the second serves it, named", "records.db", attachPeer, "peer.source_changes", "path", "root-B"},
		{"records, second", "root.db", attachRecords, "messages", "body", "rec"},
		{"records, second, named", "root.db", attachRecords, "records.messages", "body", "rec"},
		{"records, between two folders", "root.db", attachRecords + attachPeer, "messages", "body", "rec"},
		{"records, first", "records.db", attachPeer, "messages", "body", "rec"},
		{"the user's own TEMP table", "records.db", "CREATE TEMP TABLE messages(body); ", "messages", "body", ""},
		{"the user's own TEMP table beside a folder", "root.db", attachRecords + "CREATE TEMP TABLE messages(body); ", "messages", "body", ""},
	} {
		for _, read := range []string{"count(*)", "count(" + c.column + ")"} {
			res, _, err := runSQL(t, b, nil, c.name+read, c.first, c.attach+"SELECT "+read+" FROM "+c.table)
			testutil.FailErr(t, c.name, err)
			var got []string
			for _, uncredited := range res.UncreditedRecordReads[strings.Count(c.attach, "SELECT"):] {
				got = append(got, uncredited.Root)
			}
			if strings.Join(got, ",") != c.want || (c.want != "") != (len(got) == 1) {
				t.Errorf("%s, %s: folders %q, want %q", c.name, read, got, c.want)
			}
		}
	}
}

// A name without a database is refused exactly when the name with the database
// SQLite finds it in is refused, whether or not the read names a column.
func TestAnUnqualifiedNameIsAdmittedAsTheOneItMeans(t *testing.T) {
	readers := copyTestReaders()
	readers.SourceChanges = func(context.Context, recordrelations.Request) ([]recordrelations.SourceChangesRow, []recordrelations.Incomplete, error) {
		return []recordrelations.SourceChangesRow{{Seq: 1, Path: "a.go", EffectKind: api.SourceChangeOpWrite}}, nil, nil
	}
	b := peerBroker{newCopyFixtureBroker(t, "root-A", "rec", readers), newCopyFixtureBroker(t, "root-B", "rec", readers)}
	_, _, err := runSQL(t, b.own, nil, "create", "root.db", "CREATE TABLE notes(n)")
	testutil.FailErr(t, "create own", err)
	_, _, err = runSQL(t, b.peer, nil, "create", "root.db", "CREATE TABLE messages(body TEXT); INSERT INTO messages VALUES('own')")
	testutil.FailErr(t, "create the folder's own table", err)
	const attachPeer = "ATTACH 'peer.db' AS peer; "
	reaches := map[string]*recordrelations.Reach{
		"unscoped":     nil,
		"session only": {Kinds: map[recordrelations.Kind]bool{recordrelations.SessionKind: true}, CommandExecution: true},
		"root only":    {Kinds: map[recordrelations.Kind]bool{recordrelations.RootKind: true}, CommandExecution: true},
	}
	for _, c := range []struct{ name, first, attach, table, column, place string }{
		{"record, attached", "root.db", attachRecords + attachPeer, "messages", "body", "records"},
		{"record, first", "records.db", attachPeer, "messages", "body", "main"},
		{"the folder's own table before the record", "root.db", attachPeer + attachRecords, "messages", "body", "peer"},
		{"folder, first", "root.db", attachRecords + attachPeer, "source_changes", "path", "main"},
		{"folder, attached", "records.db", attachPeer, "source_changes", "path", "peer"},
		{"coverage of a folder", "root.db", attachRecords + attachPeer, "coverage", "relation", "main"},
		{"coverage of the records", "records.db", attachPeer, "coverage", "relation", "main"},
		{"TEMP table over the record", "root.db", attachRecords + "CREATE TEMP TABLE messages(body TEXT); ", "messages", "body", "temp"},
		{"TEMP view over the record", "root.db", attachRecords + "CREATE TEMP VIEW messages AS SELECT DISTINCT n AS body FROM notes; ", "messages", "body", "temp"},
		{"record attached later", "root.db", attachPeer + "SELECT count(*) FROM messages; " + attachRecords, "messages", "body", "peer"},
	} {
		outcomes := map[ErrorKind]bool{}
		for reach, allowed := range reaches {
			b.own.reach, b.peer.reach = allowed, allowed
			for _, read := range []string{"SELECT " + c.column + " FROM %", "SELECT count(*) FROM %", "SELECT EXISTS(SELECT 1 FROM %)"} {
				ask := func(table string) (string, ErrorKind) {
					_, out, err := runSQL(t, b, nil, "ask", c.first, c.attach+strings.ReplaceAll(read, "%", table))
					if err != nil && Kind(err) != RecordsNotAvailable {
						t.Errorf("%s, %s, %s of %s: %v", c.name, reach, read, table, err)
					}
					return out, Kind(err)
				}
				named, namedKind := ask(c.place + "." + c.table)
				bare, bareKind := ask(c.table)
				if bareKind != namedKind || bare != named {
					t.Errorf("%s, %s, %s: unnamed %q (%q), named %q (%q)", c.name, reach, read, bare, bareKind, named, namedKind)
				}
				outcomes[namedKind] = true
			}
		}
		if c.table != "coverage" && (c.place == "main" || c.place == "records") && len(outcomes) != 2 {
			t.Errorf("%s: outcomes %v, want a read that is refused and one that is not", c.name, outcomes)
		}
	}
}

// A view or a WITH table with a relation's name is the user's own, also where
// none of its columns is read and SQLite names no database for it.
func TestAViewOrWithTableNamedLikeARecordRelationIsTheUsersOwn(t *testing.T) {
	b := peerBroker{newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders()), newCopyFixtureBroker(t, "root-B", "rec-actor-1", copyTestReaders())}
	_, _, err := runSQL(t, b.peer, nil, "create", "root.db", "CREATE TABLE notes(n); INSERT INTO notes VALUES(1),(1),(2); CREATE VIEW messages AS SELECT DISTINCT n FROM notes")
	testutil.FailErr(t, "create the folder's own view", err)
	withheld := &recordrelations.Reach{Kinds: map[recordrelations.Kind]bool{recordrelations.RootKind: true}, CommandExecution: true}
	b.own.reach, b.peer.reach = withheld, withheld
	const attach = attachRecords + "ATTACH 'peer.db' AS peer; "
	for _, c := range []struct{ sql, want string }{
		{"SELECT count(*) FROM peer.messages", "2\n"},
		{"SELECT count(*) FROM peer.messages WHERE EXISTS(SELECT 1 FROM peer.messages)", "2\n"},
		{"CREATE TABLE counted AS SELECT count(*) AS n FROM peer.messages; SELECT n FROM counted; DROP TABLE counted", "2\n"},
		{"WITH messages AS (SELECT DISTINCT n FROM peer.notes) SELECT count(*) FROM messages", "2\n"},
		{"WITH RECURSIVE a(n) AS (SELECT 1), messages(n) AS MATERIALIZED (SELECT n FROM peer.notes) SELECT count(*) FROM messages", "3\n"},
		{"WITH a AS (SELECT count(*) AS n FROM messages), messages AS (SELECT 1 UNION SELECT 2) SELECT n FROM a", "2\n"},
		{`WITH "Messages" AS (SELECT 1 AS n) SELECT count(*) FROM MESSAGES AS a, [messages] AS b`, "1\n"},
		{"WITH messages AS (SELECT 1 AS n) SELECT EXISTS(SELECT 1 FROM messages WHERE EXISTS(SELECT 1 FROM messages))", "1\n"},
		{"CREATE TEMP TABLE counted AS WITH messages AS (SELECT 1 AS n) SELECT count(*) AS n FROM messages; SELECT n FROM counted", "1\n"},
		{"CREATE TEMP VIEW v AS WITH messages AS (SELECT 1 AS n) SELECT count(*) AS n FROM messages; SELECT n FROM v", "1\n"},
		{"CREATE TEMP TABLE messages(n); SELECT count(*) FROM messages, temp.messages AS own", "0\n"},
	} {
		if _, out, err := runSQL(t, b, nil, "own "+c.sql, "root.db", attach+c.sql); err != nil || out != c.want {
			t.Errorf("%s: out=%q err=%v, want %q", c.sql, out, err, c.want)
		}
	}
	for _, sql := range []string{
		"SELECT count(*) FROM messages",
		"SELECT count(*) FROM messages, peer.messages AS own",
		"WITH messages AS (SELECT count(*) FROM records.messages) SELECT count(*) FROM messages",
		"SELECT (WITH messages AS (SELECT 1) SELECT count(*) FROM messages) FROM messages",
	} {
		if _, out, err := runSQL(t, b, nil, "relation", "root.db", attach+sql); Kind(err) != RecordsNotAvailable {
			t.Errorf("%s: out=%q err=%v, want %q", sql, out, err, RecordsNotAvailable)
		}
	}
}

// Every way to read a relation without a column, so that SQLite names no
// database for it, beside an object of the reader's own with the same name. The
// relation is read in each, so each is judged as a read of the relation.
func TestAnObjectOfTheSameNameNeverStandsInForTheRelation(t *testing.T) {
	var calls int
	readers := copyTestReaders()
	answer := readers.Messages
	readers.Messages = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
		calls++
		return answer(ctx, req)
	}
	const (
		with     = "WITH messages AS (SELECT 1 AS a UNION SELECT 2) "
		ownTable = "CREATE TEMP TABLE messages(a); INSERT INTO messages VALUES(1),(2); "
	)
	for _, c := range []struct{ name, before, query string }{
		{"WITH table beside a TEMP view", "CREATE TEMP VIEW v AS SELECT 1 AS n FROM messages; ", with + "SELECT count(*) AS n FROM v"},
		{"WITH table beside a view that counts", "CREATE TEMP VIEW v AS SELECT count(*) AS n FROM messages; ", with + "SELECT n FROM v"},
		{"WITH table beside a view of a view", "CREATE TEMP VIEW inner_v AS SELECT 1 AS n FROM records.messages; CREATE TEMP VIEW v AS SELECT n FROM inner_v; ", with + "SELECT sum(n) AS n FROM v, messages"},
		{"WITH table beside a compound view", "CREATE TEMP VIEW v AS SELECT 5 AS n UNION ALL SELECT 1 FROM [Messages]; ", with + "SELECT n FROM v"},
		{"two WITH tables, one named like the view", "CREATE TEMP VIEW v AS SELECT 1 AS n FROM messages; ", "WITH v AS (SELECT 1 AS a), messages AS (SELECT a FROM v) SELECT count(*) AS n FROM temp.v, messages"},
		{"recursive WITH table", "CREATE TEMP VIEW v AS SELECT 1 AS n FROM messages; ", "WITH RECURSIVE messages(a) AS (SELECT 1 UNION ALL SELECT a+1 FROM messages WHERE a<3) SELECT count(*) AS n FROM messages, v"},
		{"WITH table and the named relation", "", with + "SELECT count(*) AS n FROM messages, records.messages AS r"},
		{"nested WITH table", "", "SELECT (WITH messages AS (SELECT 1 AS a) SELECT count(*) FROM messages) AS n FROM messages"},
		{"TEMP table beside the named relation", ownTable, "SELECT (SELECT count(*) FROM temp.messages) + (SELECT count(*) FROM records.messages) AS n"},
		{"TEMP table, other case and quotes", ownTable, "SELECT EXISTS(SELECT 1 FROM \"Messages\") + EXISTS(SELECT 1 FROM RECORDS.[MESSAGES]) AS n"},
		{"TEMP table beside a view of the relation", ownTable + "CREATE TEMP VIEW v AS SELECT count(*) AS n FROM records.messages; ", "SELECT n FROM v, temp.messages"},
		{"saved table beside the named relation", "CREATE TABLE messages(a); ", "SELECT (SELECT count(*) FROM main.messages) + (SELECT count(*) FROM records.messages) AS n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := func(reach *recordrelations.Reach, sql string) (int, error) {
				b := newCopyFixtureBroker(t, "root-A", "rec-actor-1", readers)
				b.reach, calls = reach, 0
				_, _, err := runSQL(t, b, nil, "ask", "root.db", attachRecords+c.before+sql)
				return calls, err
			}
			withheld := &recordrelations.Reach{Kinds: map[recordrelations.Kind]bool{recordrelations.RootKind: true}, CommandExecution: true}
			copied := "CREATE TABLE copied AS " + c.query
			if read, err := run(nil, c.query); err != nil || read == 0 {
				t.Fatalf("control: %d reads, %v; want the relation read", read, err)
			}
			if _, err := run(nil, copied); Kind(err) != RecordsCopyRefused {
				t.Errorf("a saved copy: %v, want %q", err, RecordsCopyRefused)
			}
			for _, sql := range []string{c.query, copied, "EXPLAIN " + c.query, "EXPLAIN QUERY PLAN " + c.query} {
				if read, err := run(withheld, sql); Kind(err) != RecordsNotAvailable || read != 0 {
					t.Errorf("%s: %d reads, %v; want %q without a read", sql, read, err, RecordsNotAvailable)
				}
			}
		})
	}
	// SQLite refuses a WITH table that reads its own name, so its name inside
	// itself never means the relation.
	for _, sql := range []string{
		"WITH messages AS (SELECT count(*) AS n FROM messages) SELECT n FROM messages",
		"WITH messages AS (WITH b AS (SELECT count(*) AS n FROM messages) SELECT n FROM b) SELECT n FROM messages",
		"WITH RECURSIVE messages(n) AS (SELECT count(*) FROM messages UNION ALL SELECT n+1 FROM messages WHERE n<3) SELECT n FROM messages",
	} {
		calls = 0
		if _, out, err := runSQL(t, newCopyFixtureBroker(t, "root-A", "rec-actor-1", readers), nil, "ask", "root.db", attachRecords+sql); err == nil || calls != 0 {
			t.Errorf("%s: out=%q with %d reads, want an error without a read", sql, out, calls)
		}
	}
}
