package shell

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProtectedManifest(t *testing.T) {
	h := graphHost(t)
	objects, err := schema.Objects()
	testutil.FailErr(t, "objects", err)
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE user_data(calls); CREATE TABLE investigations(x); CREATE TABLE edit_plans(y); INSERT INTO user_data(calls) VALUES(8)")
	s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h, OperationID: "matrix", Stdout: io.Discard, Stderr: io.Discard, AdmitWrite: func(context.Context, Write) error { return nil }}, mainPath, false)
	testutil.FailErr(t, "open workspace", err)
	defer s.close(t.Context())
	if err := s.script(t.Context(), strings.NewReader("ATTACH '/db/peer.db' AS Other; BEGIN; CREATE TEMP TABLE shadow(x);")); err != nil {
		testutil.FailErr(t, "script", err)
	}
	deny := func(q string) {
		t.Helper()
		s.statements = 0
		if err := s.script(t.Context(), strings.NewReader("SAVEPOINT probe")); err != nil {
			testutil.FailErr(t, "script", err)
		}
		if err := s.script(t.Context(), strings.NewReader(q)); err == nil {
			t.Errorf("accepted %q", q)
		}
		if err := s.script(t.Context(), strings.NewReader("ROLLBACK TO probe; RELEASE probe")); err != nil {
			t.Fatalf("%q recovery %v", q, err)
		}
	}
	for _, o := range objects {
		name := quote(strings.ToUpper(o.Name))
		if o.Kind == schema.Catalog {
			deny("DELETE FROM howl." + name)
			deny("DROP TABLE howl." + name)
			continue
		}
		deny("CREATE TEMP TABLE " + name + "(i)")
		deny("CREATE TEMP VIEW " + name + " AS SELECT 1")
		deny("ALTER TABLE temp.shadow RENAME TO " + name)
		deny("CREATE INDEX " + name + " ON user_data(calls)")
		switch o.Kind {
		case schema.Record:
			// Every write form ends in the records code, including column
			// changes SQLite refuses before authorizing and drops from the
			// read-only peer.
			for _, db := range []string{"", "main.", "other."} {
				target := db + name
				for _, q := range []string{
					"DROP TABLE " + target, "DROP TABLE IF EXISTS " + target,
					"ALTER TABLE " + target + " RENAME TO renamed_record",
					"ALTER TABLE " + target + " ADD COLUMN extra",
					"ALTER TABLE " + target + " DROP COLUMN " + o.Columns[0].Name,
					"DELETE FROM " + target, "INSERT INTO " + target + " DEFAULT VALUES",
					"UPDATE " + target + " SET " + o.Columns[0].Name + " = NULL",
				} {
					deny(q)
					s.statements = 0
					if err := s.script(t.Context(), strings.NewReader(q)); Kind(err) != RecordsReadOnly {
						t.Errorf("%q ended in %s, want %s", q, Kind(err), RecordsReadOnly)
					}
				}
			}
		case schema.Graph, schema.View, schema.Intent:
			for _, db := range []string{"", "main.", "other."} {
				target := db + name
				ddl := "TABLE"
				if o.Kind == schema.View {
					ddl = "VIEW"
				}
				deny("DROP " + ddl + " " + target)
				deny("ALTER TABLE " + target + " ADD COLUMN extra")
				deny("DELETE FROM " + target + " AS target")
				if o.Kind != schema.Intent {
					deny("INSERT INTO " + target + " DEFAULT VALUES")
				}
			}
		case schema.Index:
			deny("DROP INDEX " + name)
		default:
			t.Fatalf("unclassified manifest type %d", o.Kind)
		}
	}
	for _, q := range []string{"CREATE TEMP VIEW x AS SELECT * FROM main.howl_owner", "CREATE TEMP VIEW x AS SELECT * FROM catalog.investigations", "ATTACH ':memory:' AS peer", "SELECT :x,@x"} {
		deny(q)
	}
	if err := s.script(t.Context(), strings.NewReader("ROLLBACK")); err != nil {
		testutil.FailErr(t, "script", err)
	}
	if len(s.result.Commits) != 0 || h.loads != 0 {
		t.Fatalf("manifest probe caused effects %+v loads=%d", s.result, h.loads)
	}
	invoke(t, h, "positive", 0, "8\n", mainPath, "SELECT calls FROM user_data")
	for i, q := range []string{"ALTER TABLE user_data ADD COLUMN note TEXT", "ALTER TABLE user_data RENAME COLUMN note TO refs", "ALTER TABLE user_data DROP COLUMN refs", "ALTER TABLE user_data RENAME TO queue"} {
		invoke(t, h, fmt.Sprintf("alter-%d", i), 0, "", mainPath, q)
	}
}

func TestSchemaProjection(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "setup", 0, "", mainPath, "CREATE TABLE q(n); CREATE INDEX visible ON q(n); ATTACH '/db/peer.db' AS p; CREATE TABLE private_copy AS SELECT * FROM p.calls")
	h.blocked["rootB"] = true
	loads := h.loads
	for _, name := range []string{"sqlite_schema", "main.sqlite_master"} {
		invoke(t, h, "filtered", 0, "calls|CREATE VIRTUAL TABLE calls USING graph\n", mainPath, "SELECT name,sql FROM "+name+" WHERE name='calls'")
		invoke(t, h, "ordered", 0, "q\nvisible\n", mainPath, "SELECT s.name FROM "+name+" AS s WHERE s.name IN ('q','private_copy','visible') OR s.name LIKE 'howl_%' ORDER BY 1 LIMIT 10")
		invoke(t, h, "hidden", 0, "0\n", mainPath, "SELECT count(*) FROM "+name+" WHERE name LIKE 'howl_%'")
		for _, q := range []string{"SELECT * FROM " + name + " JOIN q", "SELECT * FROM " + name + ",q", "SELECT (SELECT count(*) FROM q) FROM " + name, "WITH z AS (SELECT * FROM " + name + ") SELECT * FROM z", "SELECT * FROM temp.howl_metadata", "CREATE TABLE copy AS SELECT * FROM " + name} {
			invoke(t, h, "deny", 1, "", mainPath, q)
		}
	}
	if h.loads != loads {
		t.Errorf("metadata caused %d graph loads", h.loads-loads)
	}
}

func TestMixedMetadataOrigins(t *testing.T) {
	h := graphHost(t)
	const attach = "ATTACH '/db/peer.db' AS p; "
	invoke(t, h, "peer", 0, "", "/db/peer.db", "CREATE TABLE local_only(n)")
	invoke(t, h, "catalog", 0, "local_only\n", mainPath, attach+`SELECT "m".name FROM "p"."sqlite_master" AS "m" WHERE name='local_only'`)
	for _, tail := range []string{"p.local_only", "main.howl_owner", "temp.howl_metadata", "p.sqlite_schema", "catalog.investigations", "(SELECT 1)"} {
		for _, project := range []string{"count(*)", "x.name"} {
			invoke(t, h, "mixed", 1, "", mainPath, attach+`SELECT `+project+` FROM "p".sqlite_schema AS "x", `+tail+` AS z WHERE 0`)
		}
	}
	if h.loads != 0 {
		t.Errorf("metadata loaded graph %d times", h.loads)
	}
}

func TestColumnAuthority(t *testing.T) {
	h := graphHost(t)
	objects, err := schema.Objects()
	testutil.FailErr(t, "objects", err)
	h.facts["coverage"][0][2] = int64(0)
	h.facts["diagnostics"] = [][]any{{"unknown_result_use", "analysis", "calls", "python", "a.py", int64(3), int64(1), "s", nil, int64(1)}}
	h.facts["calls"][0][4] = nil
	h.facts["calls"][0][9] = "unknown"
	s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h, OperationID: "columns", Stdout: io.Discard, Stderr: io.Discard}, mainPath, false)
	testutil.FailErr(t, "open workspace", err)
	defer s.close(t.Context())
	controls, proofs := 0, 0
	for _, obj := range objects {
		if obj.Kind == schema.Index {
			continue
		}
		table := obj.Qualified()
		for _, c := range obj.Columns {
			col := quote(c.Name)
			// The same column must be protected for accessible and zero-row writes,
			// independently of whether the user could have read its contents.
			q := "UPDATE " + table + " AS x SET " + col + "=x." + col + " WHERE 0"
			s.statements = 0
			if err := s.script(t.Context(), strings.NewReader(q)); err == nil {
				t.Errorf("accepted %s", q)
			}
			controls++
		}
	}
	if h.loads != 0 {
		t.Fatalf("denials read source %d times", h.loads)
	}
	for _, obj := range objects {
		if obj.Name != "calls" {
			continue
		}
		for _, c := range obj.Columns {
			status := 0
			if c.Name == "returned" || c.Name == "result_use" {
				status = 3
			}
			col := "x." + quote(strings.ToUpper(c.Name))
			for _, sql := range []string{
				"SELECT " + col + " AS unrelated FROM calls AS x LIMIT 0",
				"SELECT 1 FROM calls AS x WHERE " + col + " IS NULL LIMIT 0",
				"SELECT 1 FROM calls AS x ORDER BY " + col + " LIMIT 0",
			} {
				invoke(t, h, "proof", status, "", "-readonly", mainPath, sql)
				proofs++
			}
		}
	}
	t.Logf("protected column update probes=%d evidence checks=%d", controls, proofs)
}
