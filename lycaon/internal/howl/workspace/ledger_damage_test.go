package workspace_test

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestContradictoryLedgerIsDamage(t *testing.T) {
	ledger := func(dir string) string { return filepath.Join(dir, "bindings.sqlite") }
	execute := func(statement string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			db, err := sql.Open("sqlite", ledger(dir))
			testutil.FailErr(t, "open ledger", err)
			result, err := db.ExecContext(t.Context(), statement)
			testutil.FailErr(t, "change ledger", errors.Join(err, db.Close()))
			if n, err := result.RowsAffected(); err != nil || n == 0 {
				t.Fatalf("%s changed %d rows, %v", statement, n, err)
			}
		}
	}
	for name, damage := range map[string]func(*testing.T, string){
		"namespace":  execute("UPDATE namespaces SET name='other'"),
		"generation": execute("UPDATE generations SET epoch=epoch+1000"),
		"no content": func(t *testing.T, dir string) {
			testutil.FailErr(t, "empty ledger", os.Truncate(ledger(dir), 0))
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			r := roots(root("src", "src"))
			dir := t.TempDir()
			d := workspace.NewDirectory(dir, nil)
			frame, err := d.Capture(ctx, r, r.Scope)
			testutil.FailErr(t, "capture", err)
			in, err := operand(t, frame, frame.Entries()[0], new(testBudget), true)
			testutil.FailErr(t, "open", err)
			in.OperationID = "create"
			in.Args = append(in.Args, "CREATE TABLE kept(n)")
			_, err = shell.Run(ctx, in)
			testutil.FailErr(t, "persist ledger", err)
			testutil.FailErr(t, "close", d.Close())
			damage(t, dir)
			again := workspace.NewDirectory(dir, nil)
			defer func() { _ = again.Close() }()
			_, err = again.Capture(ctx, r, r.Scope)
			if shell.Kind(err) != shell.Recovery {
				t.Errorf("answered %v", err)
			}
		})
	}
}
