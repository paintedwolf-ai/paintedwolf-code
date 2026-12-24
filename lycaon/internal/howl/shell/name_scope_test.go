package shell

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// A name means what SQLite takes it for: TEMP, then main, then the attached
// databases. A user's own table is therefore never taken for the host relation
// of the same name, and the relation is still protected where it is meant.
func TestAUsersTableIsNotTheRelationOfItsName(t *testing.T) {
	catalog, err := recordrelations.Load()
	if err != nil {
		t.Fatalf("load catalog: %v", err)
	}
	objects, err := schema.Objects()
	if err != nil {
		t.Fatalf("load workspace schema: %v", err)
	}
	// A graph table comes before the relation of its name, and no user table can
	// take its place.
	graph := map[string]bool{}
	for _, object := range objects {
		if object.Kind == schema.Graph {
			graph[object.Name] = true
		}
	}
	var rels []recordrelations.Relation
	for _, name := range catalog.Names() {
		rel, _ := recordrelations.Lookup(string(name))
		rels = append(rels, rel)
	}
	readers := catalogAllFakeReaders(t, rels)
	for _, rel := range rels {
		if rel.Database != recordrelations.RecordsDatabase || graph[string(rel.Name)] {
			continue
		}
		t.Run(string(rel.Name), func(t *testing.T) {
			broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", readers)
			run := func(id, sql string) (string, error) {
				_, out, err := runSQL(t, broker, nil, id, "root.db", "ATTACH 'records.db' AS records; "+fmt.Sprintf(sql, rel.Name))
				return strings.TrimSpace(out), err
			}
			if _, err := run("drop-relation", "DROP TABLE %s"); Kind(err) != RecordsReadOnly {
				t.Errorf("drop of the relation = %v, want %s", err, RecordsReadOnly)
			}
			if _, err := run("setup", "CREATE TABLE notes(n INTEGER); CREATE TABLE %[1]s(own INTEGER); INSERT INTO %[1]s VALUES(7),(8); CREATE VIEW counted AS SELECT count(*) AS n FROM %[1]s"); err != nil {
				t.Fatalf("create the user's table: %v", err)
			}
			for id, sql := range map[string]string{
				"column": "INSERT INTO notes SELECT own FROM %s RETURNING n",
				"count":  "INSERT INTO notes SELECT count(*) FROM %s RETURNING n+5",
				"exists": "INSERT INTO notes SELECT 7 WHERE EXISTS (SELECT 1 FROM %s) RETURNING n",
				"view":   "/* %s */ INSERT INTO notes SELECT n FROM counted RETURNING n+5",
			} {
				if out, err := run(id, sql); err != nil || !strings.HasPrefix(out, "7") {
					t.Errorf("%s from the user's table = %q, %v", id, out, err)
				}
			}
			if where := catalogWhereRequires(t, rel); where == "" && !rel.Persistable {
				if _, err := run("relation-count", "INSERT INTO notes SELECT count(*) FROM records.%s"); Kind(err) != RecordsCopyRefused {
					t.Errorf("count of the relation = %v, want %s", err, RecordsCopyRefused)
				}
			}
			if out, err := run("temp", "CREATE TEMP TABLE %[1]s(own INTEGER); INSERT INTO notes SELECT count(*) FROM %[1]s RETURNING n"); err != nil || out != "0" {
				t.Errorf("count of the TEMP table = %q, %v", out, err)
			}
			if _, err := run("drop", "DROP VIEW counted; DROP TABLE %s"); err != nil {
				t.Errorf("drop of the user's table: %v", err)
			}
		})
	}
}
