package shell

import (
	"maps"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A saved database connects each relation when a statement first names it. What
// that takes is no part of the statement, whose reads are its own columns in the
// database it names, or in the first that SQLite finds when it names none.
func TestReadSetIsTheStatementsOwn(t *testing.T) {
	const peerPath = "/db/peer.db"
	h := graphHost(t)
	open := func(path string) *session {
		s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h}, path, false)
		testutil.FailErr(t, "open "+path, err)
		return s
	}
	for _, path := range []string{mainPath, peerPath} {
		testutil.FailErr(t, "save "+path, open(path).close(t.Context()))
	}
	s := open(mainPath)
	defer func() { testutil.FailErr(t, "close", s.close(t.Context())) }()
	testutil.FailErr(t, "attach peer", s.executeAttach(t.Context(), attachRequest{add: true, alias: "peer", operand: peerPath}))

	objects, err := schema.Objects()
	testutil.FailErr(t, "load workspace schema", err)
	for _, object := range objects {
		if object.Kind != schema.Graph && object.Kind != schema.Record {
			continue
		}
		column := object.Columns[len(object.Columns)-1].Name
		for _, read := range []struct{ alias, from, selected, column string }{
			{"peer", "peer." + object.Name, `"` + column + `"`, column},
			{"main", "main." + object.Name, `"` + column + `"`, column},
			{"peer", "peer." + object.Name, "count(*)", ""},
			{"main", object.Name, "count(*)", ""},
		} {
			sql := "SELECT " + read.selected + " FROM " + read.from
			plan, err := s.store.policy.Compile(t.Context(), s.store.c, sql, []string{"SELECT"})
			testutil.FailErr(t, "compile "+sql, err)
			own := admit.Object{DB: read.alias, Name: object.Name}
			if len(plan.Reads) != 1 || !maps.Equal(plan.Reads[own], map[string]bool{read.column: true}) {
				t.Errorf("reads of %q = %v, want those of %s only", sql, plan.Reads, read.alias)
			}
		}
	}
}
