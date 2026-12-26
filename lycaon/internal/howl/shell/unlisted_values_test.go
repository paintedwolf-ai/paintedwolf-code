package shell

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// closedRecordColumn is one column of a record relation with a declared list.
type closedRecordColumn struct {
	object schema.Object
	column schema.Column
	pins   string
}

func (c closedRecordColumn) database() string {
	if c.object.Records {
		return recordsPath
	}
	return mainPath
}

func (c closedRecordColumn) read(condition string) string {
	return "SELECT * FROM " + c.object.Name + " WHERE " + c.pins + condition
}

func closedRecordColumns(t *testing.T) []closedRecordColumn {
	t.Helper()
	var out []closedRecordColumn
	for _, list := range [](func() ([]schema.Object, error)){schema.Objects, schema.Records} {
		objects, err := list()
		testutil.FailErr(t, "schema", err)
		for _, o := range objects {
			rel, ok := recordrelations.Lookup(o.Name)
			if o.Kind != schema.Record || !ok {
				continue
			}
			var pins strings.Builder
			for _, q := range rel.Requires {
				pins.WriteString(q.Column + " = 'x' AND ")
			}
			for _, c := range o.Columns {
				if len(c.Allowed) > 0 {
					out = append(out, closedRecordColumn{object: o, column: c, pins: pins.String()})
				}
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("no record relation has a closed column")
	}
	return out
}

func unlistedIn(t *testing.T, database, query string, readers *recordrelations.Readers) []UnlistedValue {
	t.Helper()
	h := graphHost(t)
	h.records = readers
	result, err := Run(t.Context(), Invocation{Args: []string{database, query}, Broker: creditRecordsHost{testHost: h, readers: readers}, Budget: h, OperationID: "unlisted", Stdout: io.Discard, Stderr: io.Discard})
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return result.UnlistedValues
}

// Every closed column of every record relation reports a value outside its list
// that left the answer empty, and stays silent about the values it lists.
func TestUnlistedValueIsReportedForEveryClosedColumn(t *testing.T) {
	calls := 0
	readers := countingReaders(&calls)
	for _, c := range closedRecordColumns(t) {
		found := unlistedIn(t, c.database(), c.read(c.column.Name+" = 'not-listed'"), readers)
		if len(found) != 1 || found[0].Relation != c.object.Name || found[0].Column != c.column.Name || !slices.Equal(found[0].Allowed, c.column.Allowed) {
			t.Errorf("%s.%s: reported %+v", c.object.Name, c.column.Name, found)
		}
		if found := unlistedIn(t, c.database(), c.read(c.column.Name+" = '"+c.column.Allowed[0]+"'"), readers); len(found) != 0 {
			t.Errorf("%s.%s: listed value reported %+v", c.object.Name, c.column.Name, found)
		}
	}
}

// A value is reported only where it alone explains the empty answer.
func TestUnlistedValueExplainsTheEmptyAnswer(t *testing.T) {
	calls := 0
	readers := countingReaders(&calls)
	readers.Messages = seededRecordReaders().Messages
	for query, reported := range map[string]bool{
		"SELECT body FROM messages WHERE role = 'model'":                                                                          true,
		"SELECT body FROM messages WHERE role == 'model'":                                                                         true,
		"SELECT body FROM messages WHERE 'model' = role":                                                                          true,
		"SELECT body FROM messages WHERE role IN ('model', 'human')":                                                              true,
		"SELECT m.body FROM messages m JOIN costs c ON c.part = m.body WHERE m.role = 'model'":                                    true,
		"SELECT body FROM messages WHERE role = 'assistant'":                                                                      false,
		"SELECT body FROM messages WHERE role IN ('model', 'assistant')":                                                          false,
		"SELECT body FROM messages WHERE role IN ('model', 'user')":                                                               false,
		"SELECT body FROM messages WHERE role = 'model' OR message_id = 'absent'":                                                 false,
		"SELECT count(*) FROM messages WHERE role = 'model'":                                                                      false,
		"SELECT body FROM messages WHERE role = 'model' UNION SELECT part FROM costs":                                             false,
		"SELECT m.body FROM messages m LEFT JOIN messages n ON n.role = 'model' WHERE m.message_id = 'none'":                      false,
		"SELECT part FROM costs WHERE part NOT IN (SELECT body FROM messages WHERE role = 'model')":                               false,
		"SELECT body FROM messages WHERE role = lower('MODEL')":                                                                   true,
		"SELECT 'model', body FROM messages WHERE role = lower('MODEL')":                                                          true,
		"SELECT body FROM messages WHERE body = 'model' AND role = lower('MODEL')":                                                true,
		"SELECT body FROM messages WHERE role = 'mod' || 'el'":                                                                    true,
		"SELECT c.part FROM costs c JOIN costs c2 ON NOT EXISTS (SELECT 1 FROM messages WHERE role = 'model') LIMIT 1 OFFSET 999": false,
		"SELECT body FROM messages WHERE role = 'model' LIMIT 1 OFFSET 999":                                                       true,
	} {
		if found := unlistedIn(t, recordsPath, query, readers); (len(found) > 0) != reported {
			t.Errorf("%s: reported %+v, want %t", query, found, reported)
		}
	}
}

func TestUnlistedValueFromJoinedTableAndParameters(t *testing.T) {
	calls := 0
	readers := countingReaders(&calls)
	readers.Messages = seededRecordReaders().Messages
	readers.Costs = func(context.Context, recordrelations.Request) ([]recordrelations.CostsRow, []recordrelations.Incomplete, error) {
		return []recordrelations.CostsRow{{Part: "model"}}, nil, nil
	}
	if found := unlistedIn(t, recordsPath, "SELECT m.body FROM costs c JOIN messages m ON m.role = c.part", readers); len(found) != 1 || found[0].Column != "role" {
		t.Fatalf("joined-table comparison reported %+v, want role", found)
	}
	runWithParam := func(query string, params Parameters) []UnlistedValue {
		t.Helper()
		h := graphHost(t)
		h.records = readers
		reader, err := OpenReader(t.Context(), Invocation{
			Args:        []string{recordsPath},
			Broker:      creditRecordsHost{testHost: h, readers: readers},
			Budget:      h,
			OperationID: "unlisted-param",
		})
		if err != nil {
			t.Fatalf("open reader: %v", err)
		}
		defer func() { _ = reader.Close() }()
		cur, err := reader.Execute(query, params)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		for {
			row, err := cur.Next()
			if err != nil {
				t.Fatalf("%s cursor: %v", query, err)
			}
			if row == nil {
				break
			}
		}
		if err := cur.Close(); err != nil {
			t.Fatalf("%s close: %v", query, err)
		}
		if err := reader.Close(); err != nil {
			t.Fatalf("%s reader close: %v", query, err)
		}
		return reader.UnlistedValues()
	}
	if found := runWithParam("SELECT body FROM messages WHERE role = ?", Parameters{Positional: []any{"model"}}); len(found) != 1 || found[0].Column != "role" {
		t.Fatalf("positional parameter reported %+v, want role", found)
	}
	if found := runWithParam("SELECT body FROM messages WHERE role = :r", Parameters{Named: map[string]any{"r": "model"}}); len(found) != 1 || found[0].Column != "role" {
		t.Fatalf("named parameter reported %+v, want role", found)
	}
}

// A reader returning a value outside a closed column's declared list fails the
// read instead of letting the host claim the value never occurs.
func TestReaderReturningUnlistedClosedColumnValueFails(t *testing.T) {
	calls := 0
	readers := countingReaders(&calls)
	readers.Messages = func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
		calls++
		return []recordrelations.MessagesRow{{
			MessageId: "m1",
			Ord:       1,
			Role:      "model",
			CreatedAt: "2026-01-01T00:00:00Z",
			Body:      "hello",
		}}, nil, nil
	}
	h := graphHost(t)
	h.records = readers
	reader, err := OpenReader(t.Context(), Invocation{
		Args:        []string{recordsPath},
		Broker:      creditRecordsHost{testHost: h, readers: readers},
		Budget:      h,
		OperationID: "unlisted-bad-reader",
	})
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	defer func() { _ = reader.Close() }()
	cur, err := reader.Execute("SELECT body FROM messages WHERE role = 'model'", Parameters{})
	if err == nil {
		for {
			row, nextErr := cur.Next()
			if nextErr != nil {
				err = nextErr
				break
			}
			if row == nil {
				break
			}
		}
		if closeErr := cur.Close(); err == nil {
			err = closeErr
		}
	}
	if calls == 0 {
		t.Fatal("counting reader was not called")
	}
	if err == nil {
		t.Fatal("reader returning unlisted role value succeeded; want validation error")
	}
}
