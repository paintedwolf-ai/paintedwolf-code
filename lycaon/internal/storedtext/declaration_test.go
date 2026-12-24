package storedtext

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A column that can hold free text must say what a sweep does with it.
func TestEveryTextColumnIsDeclared(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	for _, problem := range undeclared(t, database, Declared()) {
		t.Error(problem)
	}
	_, err := database.ExecContext(t.Context(), `ALTER TABLE messages ADD COLUMN tool_echo TEXT NOT NULL DEFAULT ''`)
	testutil.FailErr(t, "add a column", err)
	if got := undeclared(t, database, Declared()); !slices.Equal(got, []string{"messages.tool_echo is not declared"}) {
		t.Fatalf("an undeclared column was reported as %q", got)
	}
}

func TestDeclaredReasonsAndOwnersAreDefined(t *testing.T) {
	declared := Declared()
	for name, table := range declared.Tables {
		for reason := range table.Reasons {
			if declared.Reasons[reason] == "" {
				t.Errorf("%s gives the undefined reason %q", name, reason)
			}
		}
		if (table.Owner == "") != (len(table.Owned) == 0) {
			t.Errorf("%s must name an owner together with its columns", name)
		}
	}
}

func undeclared(t *testing.T, database db.DBTX, declared Declaration) []string {
	t.Helper()
	stored := map[string][]string{}
	for _, table := range texts(t, database, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND sql NOT LIKE 'CREATE VIRTUAL%'
		AND name NOT IN (SELECT v.name || s.suffix FROM sqlite_master v, (SELECT '_data' suffix UNION SELECT '_idx' UNION SELECT '_content' UNION SELECT '_docsize' UNION SELECT '_config') s WHERE v.sql LIKE 'CREATE VIRTUAL%')`) {
		definition := texts(t, database, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, table)[0]
		for _, column := range texts(t, database, `SELECT name FROM pragma_table_info(?) WHERE upper(type) NOT IN ('INTEGER', 'REAL')
			AND name NOT IN (SELECT "from" FROM pragma_foreign_key_list(?))`, table, table) {
			if !listed(definition, column) {
				stored[table] = append(stored[table], column)
			}
		}
	}
	var problems []string
	for table, columns := range stored {
		known := declared.Tables[table].Columns()
		for _, column := range columns {
			if !slices.Contains(known, column) {
				problems = append(problems, table+"."+column+" is not declared")
			}
		}
	}
	for table, entry := range declared.Tables {
		columns := map[string]int{}
		for _, column := range entry.Columns() {
			columns[column]++
			if columns[column] == 2 {
				problems = append(problems, table+"."+column+" is declared twice")
			}
		}
		for column := range maps.Keys(columns) {
			if !slices.Contains(stored[table], column) {
				problems = append(problems, fmt.Sprintf("%s.%s is declared but holds no free text", table, column))
			}
		}
	}
	slices.Sort(problems)
	return problems
}

var comment = regexp.MustCompile(`--[^\n]*`)

// listed reports a column whose CHECK names every value it may hold.
func listed(definition, column string) bool {
	definition = strings.Join(strings.Fields(comment.ReplaceAllString(definition, "")), " ")
	name := `"?` + regexp.QuoteMeta(column) + `"?`
	return regexp.MustCompile(`CHECK ?\( ?(` + name + ` IS NULL OR )?` + name + ` IN \( ?'`).MatchString(definition)
}

func texts(t *testing.T, database db.DBTX, query string, args ...any) []string {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), query, args...)
	testutil.FailErr(t, "query schema", err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var text string
		testutil.FailErr(t, "scan schema", rows.Scan(&text))
		out = append(out, text)
	}
	testutil.FailErr(t, "read schema", rows.Err())
	return out
}
