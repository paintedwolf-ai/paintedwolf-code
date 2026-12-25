package shell

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestTriggersWriteOnlyOwnedTables crosses where a trigger lives with what it
// writes, directly and through a second trigger. The agent's own tables change
// as in SQLite. Everything the host owns is refused, whatever statement the
// agent typed, and the refused statement leaves no row.
func TestTriggersWriteOnlyOwnedTables(t *testing.T) {
	objects, err := schema.Objects()
	testutil.FailErr(t, "schema", err)
	protected := map[string]string{"private": "INSERT INTO howl_commits VALUES('x',1,1,0,'','')"}
	for _, o := range objects {
		if o.Kind != schema.Intent && o.Kind != schema.Graph || protected[fmt.Sprint(o.Kind)] != "" {
			continue
		}
		protected[fmt.Sprint(o.Kind)] = "DELETE FROM " + o.Name
		if o.Kind == schema.Intent {
			values := strings.TrimSuffix(strings.Repeat("'v',", len(o.Columns)), ",")
			protected[fmt.Sprint(o.Kind)] = "INSERT INTO " + o.Name + " VALUES(" + values + ")"
		}
	}
	if len(protected) != 3 {
		t.Fatalf("the schema has no request or graph relation: %v", protected)
	}
	for _, temp := range []string{"", "TEMP "} {
		for _, nested := range []bool{false, true} {
			name := fmt.Sprintf("%snested=%v", temp, nested)
			script := func(body string) string {
				tables := fmt.Sprintf("CREATE %[1]sTABLE src(n);CREATE %[1]sTABLE middle(n);CREATE %[1]sTABLE audit(n);", temp)
				if nested {
					return tables + fmt.Sprintf("CREATE %[1]sTRIGGER one AFTER INSERT ON src BEGIN INSERT INTO middle VALUES(new.n); END;CREATE %[1]sTRIGGER two AFTER INSERT ON middle BEGIN %[2]s; END;", temp, body)
				}
				return tables + fmt.Sprintf("CREATE %[1]sTRIGGER one AFTER INSERT ON src BEGIN %[2]s; END;", temp, body)
			}
			t.Run(name+"/owned", func(t *testing.T) {
				h := fixtureHost(t)
				invoke(t, h, "owned", 0, "7|1\n", mainPath, script("INSERT INTO audit VALUES(new.n)")+"INSERT INTO src VALUES(7);SELECT n,(SELECT count(*) FROM src) FROM audit")
			})
			for kind, body := range protected {
				t.Run(name+"/"+kind, func(t *testing.T) {
					h := fixtureHost(t)
					var out strings.Builder
					in := Invocation{Broker: h, Budget: h, Args: []string{mainPath, script(body) + "INSERT INTO src VALUES(7)"}, Stdout: &out, OperationID: "fire", AdmitWrite: func(context.Context, Write) error { return nil }}
					if _, err := Run(t.Context(), in); err == nil {
						t.Fatalf("%s ran from a trigger", body)
					}
					if temp == "" {
						invoke(t, h, "after", 0, "0\n", "-readonly", mainPath, "SELECT count(*) FROM src")
					}
				})
			}
		}
	}
	h := fixtureHost(t)
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE saved(n)")
	if _, err := Run(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{"-readonly", mainPath, "CREATE TRIGGER t AFTER INSERT ON saved BEGIN SELECT 1; END"}}); Kind(err) != ReadOnly {
		t.Fatalf("read-only trigger: %v (%s)", err, Kind(err))
	}
}

// TestRestoreBringsTriggersBack undoes a change to a table whose trigger
// would alter the rows if it ran while they return.
func TestRestoreBringsTriggersBack(t *testing.T) {
	h := fixtureHost(t)
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE notes(n);INSERT INTO notes VALUES(1),(2);CREATE TABLE audit(n);CREATE TRIGGER bump AFTER INSERT ON notes BEGIN UPDATE notes SET n=n+10; INSERT INTO audit VALUES(new.n); END")
	for _, change := range []string{"DELETE FROM notes", "DROP TABLE notes", "DROP TRIGGER bump;DELETE FROM notes"} {
		before := transferOwner(h, change, mainPath)
		before.Args = append(before.Args, change)
		result, err := Run(t.Context(), before)
		testutil.FailErr(t, change, err)
		generation := result.Commits[len(result.Commits)-1].Generation
		_, err = Restore(t.Context(), transferOwner(h, "undo "+change, mainPath), generation)
		testutil.FailErr(t, "undo "+change, err)
		triggers := "1\n"
		if strings.HasPrefix(change, "DROP TRIGGER") {
			triggers = "0\n"
		}
		invoke(t, h, "rows "+change, 0, "1\n2\n0\n"+triggers, "-readonly", mainPath, "SELECT n FROM notes ORDER BY n;SELECT count(*) FROM audit;SELECT count(*) FROM sqlite_schema WHERE type='trigger'")
	}
}
