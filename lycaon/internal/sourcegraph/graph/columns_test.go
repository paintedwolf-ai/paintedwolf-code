package graph

import (
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReadColumnsMatchTheSchema(t *testing.T) {
	objects, err := schema.Objects()
	testutil.FailErr(t, "list schema objects", err)
	tables := map[string]schema.Object{}
	for _, o := range objects {
		tables[o.Name] = o
	}
	for _, c := range []struct {
		table, column string
		position      int
	}{
		{"calls", "callee", callCallee},
		{"calls", "site_id", callSite},
		{"calls", "callee_id", callCalleeID},
		{"refs", "id", refID},
		{"refs", "target_id", refTarget},
		{"diagnostics", "relation", diagnosticRelation},
		{"changes", "change_id", changeID},
		{"changes", "kind", changeKind},
		{"changes", "path", changePath},
		{"changes", "line", changeLine},
		{"changes", "before_id", changeBefore},
		{"changes", "after_id", changeAfter},
		{"changes", "old_path", changeOldPath},
		{"changes", "old_line", changeOldLine},
	} {
		if got := tables[c.table].Position(c.column); got != c.position {
			t.Errorf("%s.%s is column %d, read as %d", c.table, c.column, got, c.position)
		}
	}
}
