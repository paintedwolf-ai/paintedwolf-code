package admit

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Where a secret may stand, the row is the same whatever its text is, but for
// that text itself. So SQLite computed nothing from the stand-in.
func TestAPlacedTextLeavesTheRestOfItsRowAlone(t *testing.T) {
	const mark = "@SECRET@"
	placed := []string{
		"INSERT INTO t(a, b) VALUES ('@SECRET@', 'x')",
		"INSERT INTO t VALUES ('use @SECRET@ here', 1), ('b', '@SECRET@');",
		"INSERT INTO t(a, b) VALUES ('k=' || '@SECRET@' || lower('X'), (SELECT 1))",
		"INSERT INTO t(a, b) VALUES (json_object('k', '@SECRET@', 'l', json_array('a', '@SECRET@ b')), json('{\"k\":\"@SECRET@\"}'))",
		"INSERT INTO t(a, b) SELECT a || ' @SECRET@', '@SECRET@' AS b FROM s WHERE b = 'x'",
		"INSERT INTO t(a) VALUES ('@SECRET@') RETURNING a",
		"UPDATE t SET a = '@SECRET@', b = b || ('@SECRET@') WHERE b = 'old'",
	}
	refused := []string{
		"SELECT '@SECRET@'",
		"INSERT INTO t(a) VALUES (length('@SECRET@'))",
		"INSERT INTO t(a) VALUES (upper('@SECRET@' || 'x'))",
		"INSERT INTO t(a) VALUES ('@SECRET@' = 'guess')",
		"INSERT INTO t(a) VALUES ('x' || '@SECRET@' > 'm')",
		"INSERT INTO t(a) VALUES ((SELECT '@SECRET@'))",
		"INSERT INTO t(a) VALUES (json_object('k', '@SECRET@' LIKE 's%'))",
		"INSERT INTO t(a) VALUES (json_extract('{\"k\":\"@SECRET@\"}', '$.k'))",
		"INSERT INTO t(a) VALUES (CASE WHEN 'a' < '@SECRET@' THEN 1 END)",
		"INSERT INTO t(a) VALUES (-'@SECRET@')",
		"INSERT INTO t(a) VALUES (\"@SECRET@\")",
		"INSERT INTO t(a) SELECT a FROM s WHERE b = '@SECRET@'",
		"INSERT INTO t(a) SELECT DISTINCT '@SECRET@' FROM s",
		"INSERT INTO t(a) SELECT '@SECRET@' UNION SELECT 'x'",
		"INSERT INTO t(a) SELECT '@SECRET@' FROM s ORDER BY 1",
		"INSERT INTO t(a) VALUES ('@SECRET@') RETURNING a = '@SECRET@'",
		"WITH w(x) AS (SELECT '@SECRET@') INSERT INTO t(a) SELECT x FROM w",
		"UPDATE t SET a = '@SECRET@' WHERE b = '@SECRET@'",
		"UPDATE t SET (a, b) = ('@SECRET@', 1)",
		"DELETE FROM t WHERE a = '@SECRET@'",
	}
	holds := func(token string) bool { return strings.Contains(token, mark) }
	rows := func(t *testing.T, statement, secret string) string {
		t.Helper()
		c := connection(t)
		for _, setup := range []string{"CREATE TABLE t(a, b)", "CREATE TABLE s(a, b)", "INSERT INTO s VALUES ('from', 'x')", "INSERT INTO t VALUES ('first', 'old')", strings.ReplaceAll(statement, mark, secret)} {
			_, err := c.ExecContext(t.Context(), setup)
			testutil.FailErr(t, setup, err)
		}
		found, err := c.QueryContext(t.Context(), "SELECT a, b FROM t ORDER BY rowid")
		testutil.FailErr(t, "read rows", err)
		defer func() { _ = found.Close() }()
		var out strings.Builder
		for found.Next() {
			var a, b any
			testutil.FailErr(t, "read row", found.Scan(&a, &b))
			fmt.Fprintf(&out, "%v|%v\n", a, b)
		}
		testutil.FailErr(t, "read rows", found.Err())
		return out.String()
	}
	for _, statement := range placed {
		tokens, _, err := sqlconn.Lex(connection(t), statement)
		testutil.FailErr(t, "read tokens", err)
		if !PlacesInRows(tokens, holds) {
			t.Errorf("refused: %s", statement)
			continue
		}
		short, long := rows(t, statement, "QQ"), rows(t, statement, "ZZZZZZZZ")
		if !strings.Contains(short, "QQ") || strings.ReplaceAll(short, "QQ", "ZZZZZZZZ") != long {
			t.Errorf("%s gave\n%s and\n%s", statement, short, long)
		}
	}
	for _, statement := range refused {
		tokens, _, err := sqlconn.Lex(connection(t), statement)
		testutil.FailErr(t, "read tokens", err)
		if PlacesInRows(tokens, holds) {
			t.Errorf("placed: %s", statement)
		}
	}
}

func connection(t *testing.T) *sql.Conn {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	testutil.FailErr(t, "open database", err)
	t.Cleanup(func() { _ = db.Close() })
	c, err := db.Conn(t.Context())
	testutil.FailErr(t, "connect", err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}
