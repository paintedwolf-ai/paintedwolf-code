package shell

import (
	"context"
	"database/sql"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Drive the schema reader, dynamically prepared INSERT and bound values
// through real SQLite. Literal DDL is independent of the quoting under test.
func TestCopyValuesTreatsSchemaNamesAsIdentifiers(t *testing.T) {
	const source = `src"; DELETE FROM sentinel; --`
	const target = `dst" (v) VALUES(0); DELETE FROM sentinel; --`
	const value = "'); DELETE FROM sentinel; --"
	var s session
	err := s.store.withImage(t.Context(), nil, func(ctx context.Context, c *sql.Conn) error {
		if _, err := c.ExecContext(ctx, `
CREATE TABLE sentinel(n INTEGER);
INSERT INTO sentinel VALUES(42);
CREATE TABLE "src""; DELETE FROM sentinel; --"("v""); DELETE FROM sentinel; --" TEXT);
CREATE TABLE "dst"" (v) VALUES(0); DELETE FROM sentinel; --"("v""); DELETE FROM sentinel; --" TEXT);
`); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `INSERT INTO "src""; DELETE FROM sentinel; --"(rowid,"v""); DELETE FROM sentinel; --") VALUES(7,?)`, value); err != nil {
			return err
		}
		if err := copyValues(ctx, c, c, source, target); err != nil {
			return err
		}
		var n, row int
		var got string
		if err := c.QueryRowContext(ctx, `SELECT (SELECT n FROM sentinel),rowid,"v""); DELETE FROM sentinel; --" FROM "dst"" (v) VALUES(0); DELETE FROM sentinel; --"`).Scan(&n, &row, &got); err != nil {
			return err
		}
		if n != 42 || row != 7 || got != value {
			t.Errorf("copy changed sentinel, rowid or payload: %d %d %q", n, row, got)
		}
		return nil
	})
	testutil.FailErr(t, "copy adversarial identifiers", err)
}
