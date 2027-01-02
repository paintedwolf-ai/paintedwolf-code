package shell

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A statement that does not compile is refused for what SQLite stands at, and at
// its place in the whole input, for a script as for a program that reads rows.
func TestSQLThatDoesNotCompileIsPlaced(t *testing.T) {
	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())
	_, _, err := runSQL(t, broker, nil, "seed", "root.db", "CREATE TABLE notes(id, title)")
	testutil.FailErr(t, "seed", err)
	long := strings.Repeat("a line with a: colon, $5 and it''s quote\n", 200)
	at := func(line, column int) Place { return Place{Line: line, Column: column} }
	bracket := at(2, 8)
	for name, tc := range map[string]struct {
		sql  string
		kind ErrorKind
		want SQLFaultError
	}{
		"bracket left open":    {"INSERT INTO notes(id, title)\nVALUES (1, '" + long + "'\n;", Syntax, SQLFaultError{Kind: SQLEnded, At: at(203, 1), Bracket: &bracket}},
		"ends without a mark":  {"SELECT id FROM notes WHERE", Syntax, SQLFaultError{Kind: SQLEnded, At: at(1, 27)}},
		"quote left open":      {"SELECT id,\n  'it", Syntax, SQLFaultError{Kind: SQLQuoteOpen, At: at(2, 3), Text: "'it"}},
		"word out of place":    {"SELECT 'é', id x\nFORM notes", Syntax, SQLFaultError{Kind: SQLUnexpected, At: at(2, 1), Text: "FORM"}},
		"column in a line":     {"SELECT 'é' FROM FROM notes", Syntax, SQLFaultError{Kind: SQLUnexpected, At: at(1, 17), Text: "FROM"}},
		"column not there":     {"SELECT id,\n  n.titel FROM notes n", UnknownObject, SQLFaultError{Kind: SQLNameUnresolved, At: at(2, 3), Text: "n.titel"}},
		"function not there":   {"SELECT nosuch(id) FROM notes", UnknownObject, SQLFaultError{Kind: SQLFunctionRefused, At: at(1, 8), Text: "nosuch"}},
		"table not there":      {"SELECT 1 FROM notes JOIN notez", UnknownObject, SQLFaultError{Kind: SQLTableMissing, Table: "notez"}},
		"written column":       {"INSERT INTO notes(id, titel) VALUES (1, 2)", UnknownObject, SQLFaultError{Kind: SQLColumnMissing, Table: "notes", Column: "titel"}},
		"updated column":       {"UPDATE notes SET titel = 1", UnknownObject, SQLFaultError{Kind: SQLColumnMissing, Table: "notes", Column: "titel"}},
		"own query is a table": {"WITH own AS (SELECT 1) SELECT 1 FROM own JOIN notez", UnknownObject, SQLFaultError{Kind: SQLTableMissing, Table: "notez"}},
	} {
		check := func(route string, err error, lines int) {
			t.Helper()
			got, ok := SQLFault(err)
			if !ok || Kind(err) != tc.kind {
				t.Errorf("%s, %s: %q %v, want %q with its place", name, route, Kind(err), err, tc.kind)
				return
			}
			seen := *got
			seen.Before = ""
			moved := func(p Place) Place {
				if p.Line > 0 {
					p.Line += lines
				}
				return p
			}
			want := tc.want
			want.At = moved(want.At)
			if (seen.Bracket == nil) != (want.Bracket == nil) || seen.Bracket != nil && *seen.Bracket != moved(*want.Bracket) {
				t.Errorf("%s, %s: bracket %v, want %v", name, route, seen.Bracket, want.Bracket)
			}
			seen.Bracket, want.Bracket = nil, nil
			if !reflect.DeepEqual(seen, want) {
				t.Errorf("%s, %s: %+v, want %+v", name, route, seen, want)
			}
		}
		_, _, err := runSQL(t, broker, nil, "script "+name, "root.db", "SELECT 1;\n-- a note; with a mark\n"+tc.sql)
		check("script", err, 2)
		reader, err := OpenSession(t.Context(), Invocation{Args: []string{"root.db"}, Broker: broker, Budget: copyBudget{}, OperationID: "program " + name}, false)
		testutil.FailErr(t, "open", err)
		_, err = reader.Execute(tc.sql, Parameters{})
		check("program", err, 0)
		reader.Close()
	}
}

// What is missing is answered from the declared relations: the columns of those the
// statement names, or the database that holds the table. A saved table is neither.
func TestAMissingNameIsAnsweredFromTheDeclaredRelations(t *testing.T) {
	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())
	_, _, err := runSQL(t, broker, nil, "seed", "root.db", "CREATE TABLE mine(id, title); CREATE TABLE notes(id, title)")
	testutil.FailErr(t, "seed", err)
	visible := func(names ...string) (columns []string) {
		for _, name := range names {
			rel, ok := recordrelations.Lookup(name)
			if !ok {
				t.Fatalf("%s is not declared", name)
			}
			for _, column := range rel.Columns {
				columns = append(columns, name+"."+column)
			}
		}
		return columns
	}
	for name, tc := range map[string]struct {
		database, sql string
		columns       []string
		heldBy        recordrelations.Database
	}{
		"a column of no table":          {"records.db", "SELECT message_id, landed_at FROM messages WHERE ord = 1", visible("messages"), ""},
		"a column of several":           {"records.db", "SELECT m.nosuch FROM messages m JOIN observations o", visible("messages", "observations"), ""},
		"a table named twice":           {"records.db", "SELECT a.nosuch FROM messages a JOIN messages b", visible("messages"), ""},
		"a saved table keeps its names": {"root.db", "SELECT titel FROM mine", nil, ""},
		"also under a relation's name":  {"root.db", "SELECT titel FROM notes", nil, ""},
		"a table of a folder":           {"records.db", "SELECT path FROM source_files LIMIT 1", nil, recordrelations.RootDatabase},
		"a table of the records":        {"root.db", "SELECT body FROM messages LIMIT 1", nil, recordrelations.RecordsDatabase},
		"a table of no database":        {"root.db", "SELECT body FROM nosuch LIMIT 1", nil, ""},
	} {
		_, _, err := runSQL(t, broker, nil, name, tc.database, tc.sql)
		fault, ok := SQLFault(err)
		if !ok {
			t.Errorf("%s: no fault in %v", name, err)
			continue
		}
		if !slices.Equal(fault.Columns, tc.columns) || fault.HeldBy != tc.heldBy {
			t.Errorf("%s: columns %q held by %q, want %q by %q", name, fault.Columns, fault.HeldBy, tc.columns, tc.heldBy)
		}
	}
}

// Values that do not fit a statement are no fault of its SQL.
func TestParametersThatDoNotFitAreCounted(t *testing.T) {
	h := graphHost(t)
	reader, err := OpenReader(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
	testutil.FailErr(t, "open", err)
	defer reader.Close()
	for sql, tc := range map[string]struct {
		given Parameters
		want  ParameterError
	}{
		"SELECT ?, ?":  {Parameters{Positional: []any{int64(1)}}, ParameterError{Parameters: 2, Values: 1}},
		"SELECT :name": {Parameters{Named: map[string]any{"other": int64(1)}}, ParameterError{Parameters: 1, Values: 1, Missing: ":name"}},
		"SELECT ?":     {Parameters{Named: map[string]any{"name": int64(1)}}, ParameterError{Parameters: 1, Values: 1, Missing: "?", OtherForm: true}},
		"SELECT ?1":    {Parameters{Positional: []any{int64(1)}}, ParameterError{Missing: "?1", Unsupported: true}},
	} {
		_, err := reader.Execute(sql, tc.given)
		got, ok := StatementParameters(err)
		if _, placed := SQLFault(err); !ok || placed || Kind(err) != Syntax || *got != tc.want {
			t.Errorf("%s: %q %+v, want %+v", sql, Kind(err), got, tc.want)
		}
	}
}
