package toolhost

import (
	"fmt"
	"testing"
)

func TestDatabaseTransactionEnd(t *testing.T) {
	const command = `sqlite3 "$db/root.db" `
	for _, earlier := range []bool{false, true} {
		for _, tc := range []struct {
			name, body, output, saved string
			stops                     bool
		}{
			{"end", "INSERT INTO work VALUES (2) RETURNING id;", "", "", true},
			{"quit", "INSERT INTO work VALUES (2) RETURNING id;\n.quit\nCOMMIT;", "", "", true},
			{"rollback", "INSERT INTO work VALUES (2) RETURNING id; ROLLBACK;", "", "", false},
			{"savepoint", "INSERT INTO work VALUES (2) RETURNING id; SAVEPOINT s; INSERT INTO work VALUES (3) RETURNING id; ROLLBACK TO s; COMMIT;", "2\n", "2\n", false},
			{"split", "INSERT INTO work VALUES (2) RETURNING id;' 'COMMIT;", "2\n", "2\n", false},
			{"read", "SELECT 7;", "7\n", "", false},
		} {
			t.Run(fmt.Sprintf("%s/earlier=%t", tc.name, earlier), func(t *testing.T) {
				f, _, _, _ := recordsFixture(t, []string{"root"})
				if seed := callComposedProgram(t, f, command+"'CREATE TABLE work(id INTEGER);'"); seed.Status != 0 {
					t.Fatalf("create table: %+v", seed)
				}
				prefix, saved, commits := "", "", 0
				if earlier {
					prefix, saved, commits = "INSERT INTO work VALUES (1);\n", "1\n", 1
				}
				got := callComposedProgram(t, f, command+"'"+prefix+"BEGIN;\n"+tc.body+"'")
				if got.Stdout != tc.output || got.UncertainEffects != 0 {
					t.Errorf("transaction output or certainty: %+v", got)
				}
				if tc.stops {
					if got.Status == 0 || got.Refusal == nil || got.CompletedEffects != commits {
						t.Errorf("expected stop with %d saved effects: %+v", commits, got)
					} else {
						d := got.Refusal.Details
						if d["database_commits"] != float64(commits) || d["database_resume_line"] != float64(commits+1) ||
							d["database_resume_text"] != "`BEGIN`" || d["database_resume_saved"] != nil ||
							(earlier && d["database_generation"] != float64(2)) || (!earlier && d["database_generation"] != nil) {
							t.Errorf("saved state and resume position: %+v", d)
						}
					}
				} else if got.Status != 0 || got.Refusal != nil {
					t.Errorf("unexpected transaction stop: %+v", got)
				}
				check := callComposedProgram(t, f, command+"'SELECT id FROM work ORDER BY id;'")
				if check.Status != 0 || check.Stdout != saved+tc.saved {
					t.Fatalf("saved rows: %+v, want %q", check, saved+tc.saved)
				}
			})
		}
	}
}

func TestDatabaseRollbackRowLimit(t *testing.T) {
	const command = `sqlite3 "$db/root.db" `
	for _, rollback := range []string{"ROLLBACK", "ROLLBACK TO s"} {
		t.Run(rollback, func(t *testing.T) {
			f, _, _, _ := recordsFixture(t, []string{"root"})
			end := ""
			if rollback == "ROLLBACK TO s" {
				end = "COMMIT;"
			}
			got := callComposedProgram(t, f, command+`'CREATE TABLE work(id INTEGER);
BEGIN;
SAVEPOINT s;
INSERT INTO work VALUES (1);
WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<10000) SELECT x FROM n;
`+rollback+`;
INSERT INTO work VALUES (2) RETURNING id;
SELECT sum(id) FROM work;
`+end+"'")
			if got.Status != 0 || got.Stdout != "2\n2\n" {
				t.Errorf("after discarding pending rows: status=%d output bytes=%d refusal=%+v", got.Status, len(got.Stdout), got.Refusal)
			}
			check := callComposedProgram(t, f, command+"'SELECT id FROM work;'")
			if check.Status != 0 || check.Stdout != "2\n" {
				t.Fatalf("saved rows after rollback: %+v", check)
			}
		})
	}
}
