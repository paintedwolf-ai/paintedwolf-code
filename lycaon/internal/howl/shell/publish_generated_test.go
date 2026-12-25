package shell_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/testutil"
)

// changedTable follows what a change set does to one table, so that the
// expected outcome comes from the statements and not from the publisher.
type changedTable struct {
	kind     tableKind
	name     string
	nullKeys int
	altered  bool
	renamed  bool
}

type tableKind struct {
	name         string
	columns      string // the key columns and options around v
	options      string
	insert       string // a statement with the table name and a row number
	insertNull   string // the same with NULL in the key, where that is stored
	withoutRowID bool
}

var tableKinds = []tableKind{
	{name: "integer_key", columns: "id INTEGER PRIMARY KEY, v TEXT", insert: "INSERT INTO %s(id, v) VALUES(%d, 'x')"},
	{name: "autoincrement", columns: "id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT", insert: "INSERT INTO %s(id, v) VALUES(%d, 'x')"},
	{name: "text_key", columns: "k TEXT NOT NULL PRIMARY KEY, v TEXT", insert: "INSERT INTO %s(k, v) VALUES('k%d', 'x')"},
	{name: "nullable_text_key", columns: "k TEXT PRIMARY KEY, v TEXT", insert: "INSERT INTO %s(k, v) VALUES('k%d', 'x')", insertNull: "INSERT INTO %s(k, v) VALUES(NULL, 'n%d')"},
	{name: "nullable_pair_key", columns: "a INTEGER, b TEXT, v TEXT, PRIMARY KEY(a, b)", insert: "INSERT INTO %s(a, b, v) VALUES(%d, 'b', 'x')", insertNull: "INSERT INTO %s(a, b, v) VALUES(%d, NULL, 'x')"},
	{name: "no_key", columns: "k TEXT, v TEXT", insert: "INSERT INTO %s(k, v) VALUES('k%d', 'x')"},
	{name: "without_rowid", columns: "k TEXT PRIMARY KEY, v TEXT", options: " WITHOUT ROWID", insert: "INSERT INTO %s(k, v) VALUES('k%d', 'x')", withoutRowID: true},
}

func (k tableKind) create(name string) string {
	return fmt.Sprintf("CREATE TABLE %s(%s)%s", name, k.columns, k.options)
}

// tableChanges are the steps a change set is built from. A step returns no
// statement where the table does not allow it.
var tableChanges = []struct {
	name  string
	apply func(c *changedTable, n int) string
}{
	{"insert", func(c *changedTable, n int) string {
		return fmt.Sprintf(c.kind.insert, c.name, 100+n)
	}},
	{"insert_null_key", func(c *changedTable, n int) string {
		if c.kind.insertNull == "" {
			return ""
		}
		c.nullKeys++
		return fmt.Sprintf(c.kind.insertNull, c.name, 200+n)
	}},
	{"update", func(c *changedTable, n int) string {
		return fmt.Sprintf("UPDATE %s SET v = 'u%d'", c.name, n)
	}},
	{"delete_all", func(c *changedTable, _ int) string {
		c.nullKeys = 0
		return "DELETE FROM " + c.name
	}},
	{"add_column", func(c *changedTable, n int) string {
		c.altered = true
		return fmt.Sprintf("ALTER TABLE %s ADD COLUMN extra%d TEXT DEFAULT 'd'", c.name, n)
	}},
	{"add_index", func(c *changedTable, n int) string {
		return fmt.Sprintf("CREATE INDEX by_v%d ON %s(v)", n, c.name)
	}},
	{"rename", func(c *changedTable, n int) string {
		c.renamed = true
		old := c.name
		c.name = fmt.Sprintf("renamed%d", n)
		return fmt.Sprintf("ALTER TABLE %s RENAME TO %s", old, c.name)
	}},
	{"drop", func(c *changedTable, _ int) string {
		c.nullKeys, c.altered, c.renamed = 0, false, false
		return "DROP TABLE " + c.name
	}},
}

func (c *changedTable) refusal() shell.UnsupportedShapeReason {
	switch {
	case c.nullKeys > 0:
		return shell.ShapeNullableKey
	case c.kind.withoutRowID && c.altered && !c.renamed:
		return shell.ShapeWithoutRowIDSchemaChange
	default:
		return ""
	}
}

// Every pair of changes to every kind of table either saves exactly what the
// program saw or is refused with the shape and the table, saving nothing.
func TestPublishStagedGeneratedChangeSets(t *testing.T) {
	t.Parallel()
	refused := map[shell.UnsupportedShapeReason]int{}
	for _, kind := range tableKinds {
		for _, first := range tableChanges {
			for _, second := range tableChanges {
				c := &changedTable{kind: kind, name: "t"}
				seed := kind.create("t") + "; " + fmt.Sprintf(kind.insert, "t", 1)
				var stmts []string
				applicable := true
				for i, change := range []func(*changedTable, int) string{first.apply, second.apply} {
					stmt := change(c, i)
					if stmt == "" {
						applicable = false
						break
					}
					stmts = append(stmts, stmt)
					if stmt == "DROP TABLE "+c.name {
						// A dropped table comes back empty under its first name.
						c.name = "t"
						stmts = append(stmts, kind.create("t"))
					}
				}
				if !applicable {
					continue
				}
				want := c.refusal()
				refused[want]++
				t.Run(kind.name+"/"+first.name+"/"+second.name, func(t *testing.T) {
					t.Parallel()
					publishGenerated(t, seed, append(stmts, "COMMIT"), want, c.name)
				})
			}
		}
	}
	for _, spec := range shell.UnsupportedShapeCatalog() {
		if refused[spec.Reason] == 0 {
			t.Errorf("no generated change set has the shape %s", spec.Reason)
		}
	}
}

func publishGenerated(t *testing.T, seed string, stmts []string, want shell.UnsupportedShapeReason, table string) {
	h := newPublishHarness(t, seed)
	before := h.generation(t)
	st := h.stageAndRun(t, slices.Clone(stmts)...)
	res, _, err := publishStaged(t.Context(), shell.PublishStagedRequest{
		Invocation: shell.Invocation{
			Args:        []string{h.operand},
			Broker:      h.broker,
			Budget:      h.budget,
			OperationID: "generated",
			AdmitWrite:  func(context.Context, shell.Write) error { return nil },
		},
		Stage: st,
	})
	if want == "" {
		testutil.FailErr(t, "publish", err)
		if len(res.Commits) != 1 || h.generation(t) != before+1 {
			t.Fatalf("commits=%+v generation=%d, want one after %d", res.Commits, h.generation(t), before)
		}
		assertReopenedMatchesStaged(t, st.Path(), h.committed)
		return
	}
	var shape *shell.UnsupportedShapeError
	if !errors.As(err, &shape) || shape.Reason != want || shape.Object != table {
		t.Fatalf("got %v, want %s on %s", err, want, table)
	}
	if h.generation(t) != before {
		t.Fatalf("a refused change moved the generation from %d to %d", before, h.generation(t))
	}
}
