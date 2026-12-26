package toolhost

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDatabaseApprovalIdentifiesTheExecutedStatement(t *testing.T) {
	for _, form := range []string{"literal", "stdin", "substitution"} {
		t.Run(form, func(t *testing.T) {
			ctx := t.Context()
			f, _, frame, _ := recordsFixture(t, []string{"root"})
			const command = `sqlite3 "$db/root.db"`
			if got := callComposedProgram(t, f, command+` 'CREATE TABLE work(id INTEGER); INSERT INTO work VALUES (1),(2);'`); got.Status != 0 {
				t.Fatalf("seed rows: %+v", got)
			}
			entry, err := frame.Lookup("root.db")
			testutil.FailErr(t, "root database", err)
			in, err := frame.ReviewOperand(entry, parityBudget{}, false)
			testutil.FailErr(t, "review database", err)
			meta, err := shell.Inspect(ctx, in)
			testutil.FailErr(t, "generation", err)

			sql := []string{"DELETE FROM work WHERE id = 1", "DELETE FROM work WHERE id = 2"}
			run := func(i int, allowed bool) {
				t.Helper()
				source := command + " '" + sql[i] + "'"
				if form != "literal" {
					file := fmt.Sprintf("delete%d.sql", i)
					testutil.FailErr(t, "write input", os.WriteFile(filepath.Join(f.Dir, file), []byte(sql[i]), 0600))
					source = command + " < " + file
					if form == "substitution" {
						source = command + ` "$(cat ` + file + `)"`
					}
				}
				got := callComposedProgram(t, f, source)
				if allowed {
					if got.Status != 0 {
						t.Fatalf("authorized delete: %+v", got)
					}
				} else if got.Status == 0 || got.Refusal == nil || got.Refusal.Details["database_reason"] != string(shell.ReviewRequired) {
					t.Fatalf("expected review for %s: %+v", source, got)
				}
			}
			run(0, false)
			run(1, false)
			plans, err := frame.PendingWrites(ctx, entry, meta.Generation, parityBudget{})
			testutil.FailErr(t, "list pending writes", err)
			if len(plans) != len(sql) {
				t.Fatalf("pending writes = %d, want %d", len(plans), len(sql))
			}
			for i, plan := range plans {
				if plan.Statement != sql[i] || plan.Origin.SessionID != f.Session || plan.Origin.ToolCallID == "" {
					t.Fatalf("plan %d = %+v, want %q with its command", i, plan, sql[i])
				}
			}
			_, err = frame.DecideWrite(ctx, entry, meta.Generation, plans[0].ID, plans[0].Digest, true, parityBudget{})
			testutil.FailErr(t, "allow first delete", err)
			run(1, false)
			run(0, true)
			if got := callComposedProgram(t, f, command+` 'SELECT id FROM work'`); got.Status != 0 || got.Stdout != "2\n" {
				t.Fatalf("only row 2 should remain: %+v", got)
			}
		})
	}
}

func TestDatabaseApprovalRequiresUTF8Input(t *testing.T) {
	f, _, frame, _ := recordsFixture(t, []string{"root"})
	const command = `sqlite3 "$db/root.db"`
	if got := callComposedProgram(t, f, command+` "CREATE TABLE work(name TEXT); INSERT INTO work VALUES ('é東京�');"`); got.Status != 0 {
		t.Fatalf("seed row: %+v", got)
	}
	entry, err := frame.Lookup("root.db")
	testutil.FailErr(t, "root database", err)
	in, err := frame.ReviewOperand(entry, parityBudget{}, false)
	testutil.FailErr(t, "review database", err)
	meta, err := shell.Inspect(t.Context(), in)
	testutil.FailErr(t, "generation", err)
	run := func(input string, reason shell.ErrorKind) {
		t.Helper()
		testutil.FailErr(t, "write input", os.WriteFile(filepath.Join(f.Dir, "input.sql"), []byte("SELECT 1;\n"+input), 0600))
		got := callComposedProgram(t, f, command+" < input.sql")
		if got.Status == 0 || got.Refusal == nil || got.Refusal.Details["database_reason"] != string(reason) || got.Refusal.Details["database_line"] != float64(2) {
			t.Errorf("input %q: want %s, got %+v", input, reason, got)
		}
	}
	for _, bad := range []string{"\xff", "\xfe"} {
		run("DELETE FROM work WHERE name = '"+bad+"'", shell.Syntax)
		run(".parameter set :name '"+bad+"'\nDELETE FROM work WHERE name = :name", shell.Syntax)
	}
	plans, err := frame.PendingWrites(t.Context(), entry, meta.Generation, parityBudget{})
	testutil.FailErr(t, "pending writes", err)
	if len(plans) != 0 {
		t.Fatalf("invalid inputs left %d decisions", len(plans))
	}
	if got := callComposedProgram(t, f, command+` 'SELECT name FROM work'`); got.Status != 0 || got.Stdout != "é東京�\n" {
		t.Fatalf("unexpected change after rejected input: %+v", got)
	}
	const valid = "DELETE FROM work WHERE name = 'é東京�'"
	run(valid, shell.ReviewRequired)
	plans, err = frame.PendingWrites(t.Context(), entry, meta.Generation, parityBudget{})
	testutil.FailErr(t, "pending valid write", err)
	if len(plans) != 1 || plans[0].Statement != "\n"+valid {
		t.Fatalf("expected one pending statement %q, got %+v", "\n"+valid, plans)
	}
}
