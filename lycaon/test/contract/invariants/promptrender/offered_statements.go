package promptrender

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
)

var (
	recordsCall   = regexp.MustCompile(`sqlite3(?: -readonly)? (?:"[^"\n]*records\.db"|[^\s"]*records\.db)`)
	quotedSQL     = regexp.MustCompile(`^ "([^"]*)"`)
	heredocSQL    = regexp.MustCompile(`(?s)^ <<'SQL'\n(.*?)\nSQL`)
	insertChange  = regexp.MustCompile(`(?is)^\s*INSERT\s+INTO\s+(\w+)\s*\(([^)]*)\)\s*(VALUES|SELECT)\b`)
	updateChange  = regexp.MustCompile(`(?is)^\s*UPDATE\s+(\w+)\s+SET\s+(.*?)(?:\s+WHERE\s|$)`)
	deleteChange  = regexp.MustCompile(`(?is)^\s*DELETE\s+FROM\s+(\w+)\b`)
	sqlText       = regexp.MustCompile(`'(?:[^']|'')*'`)
	assignedName  = regexp.MustCompile(`(\w+)\s*=`)
	placeholder   = regexp.MustCompile(`<[^<>\n]+>`)
	recordChanges atomic.Int64
)

// offeredStatementViolations holds every statement on the session records that a
// text offers its reader to the host's own answers: it compiles against the
// declared tables, and the reader may make that change with those columns.
func offeredStatementViolations(text string, reader prompts.Reader) []toolvocabtest.SubjectViolation {
	var out []toolvocabtest.SubjectViolation
	for _, at := range recordsCall.FindAllStringIndex(text, -1) {
		rest := text[at[1]:]
		report := func(claim, reason string) {
			out = append(out, toolvocabtest.SubjectViolation{
				Claim: claim, Reason: reason, Line: 1 + strings.Count(text[:at[0]], "\n"),
			})
		}
		statement := quotedSQL.FindStringSubmatch(rest)
		if statement == nil {
			statement = heredocSQL.FindStringSubmatch(rest)
		}
		if statement == nil {
			report(text[at[0]:at[1]], "offers the session records without a statement that can be read")
			continue
		}
		if strings.HasPrefix(statement[1], ".") {
			continue
		}
		if err := compileRecordStatement(statement[1]); err != nil {
			report(statement[1], "does not compile: "+err.Error())
			continue
		}
		change, ok := readRecordChange(statement[1])
		if !ok {
			continue
		}
		recordChanges.Add(1)
		if !reader.CanWriteRecordRelation(change.relation, change.form, change.columns...) {
			report(statement[1], "its reader may not make this change")
		}
	}
	return out
}

type recordChange struct {
	relation recordrelations.Name
	form     recordrelations.WriteFormKind
	columns  []string
}

// readRecordChange reads the table, form and columns of a statement that
// compiled. It is false for one that only reads.
func readRecordChange(statement string) (recordChange, bool) {
	if m := insertChange.FindStringSubmatch(statement); m != nil {
		form := recordrelations.WriteFormInsert
		if strings.EqualFold(m[3], "SELECT") {
			form = recordrelations.WriteFormInsertSelect
		}
		var columns []string
		for name := range strings.SplitSeq(m[2], ",") {
			columns = append(columns, strings.TrimSpace(name))
		}
		return recordChange{recordrelations.Name(m[1]), form, columns}, true
	}
	if m := updateChange.FindStringSubmatch(statement); m != nil {
		var columns []string
		for _, name := range assignedName.FindAllStringSubmatch(sqlText.ReplaceAllString(m[2], "''"), -1) {
			columns = append(columns, name[1])
		}
		return recordChange{recordrelations.Name(m[1]), recordrelations.WriteFormUpdate, columns}, true
	}
	if m := deleteChange.FindStringSubmatch(statement); m != nil {
		return recordChange{recordrelations.Name(m[1]), recordrelations.WriteFormDelete, nil}, true
	}
	return recordChange{}, false
}

var recordTables = sync.OnceValues(func() (*sql.DB, error) {
	objects, err := schema.Records()
	if err != nil {
		return nil, err
	}
	store, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	store.SetMaxOpenConns(1)
	for _, table := range objects {
		columns := make([]string, len(table.Columns))
		for i, column := range table.Columns {
			columns[i] = `"` + column.Name + `"`
		}
		if _, err := store.ExecContext(context.Background(),
			fmt.Sprintf(`CREATE TABLE "%s" (%s)`, table.Name, strings.Join(columns, ", "))); err != nil {
			return nil, err
		}
	}
	return store, nil
})

var compiledStatements sync.Map

// compileRecordStatement compiles a statement as its reader would run it. A
// <word> outside a text stands for the number that the reader puts there.
func compileRecordStatement(statement string) error {
	if seen, ok := compiledStatements.Load(statement); ok {
		err, _ := seen.(error)
		return err
	}
	store, err := recordTables()
	if err != nil {
		return err
	}
	var bound strings.Builder
	last := 0
	for _, at := range sqlText.FindAllStringIndex(statement, -1) {
		bound.WriteString(placeholder.ReplaceAllString(statement[last:at[0]], "1"))
		bound.WriteString(statement[at[0]:at[1]])
		last = at[1]
	}
	bound.WriteString(placeholder.ReplaceAllString(statement[last:], "1"))
	// EXPLAIN compiles the statement and changes nothing.
	rows, err := store.QueryContext(context.Background(), "EXPLAIN "+bound.String())
	if err == nil {
		err = rows.Close()
	}
	if err == nil {
		err = rows.Err()
	}
	compiledStatements.Store(statement, err)
	return err
}
