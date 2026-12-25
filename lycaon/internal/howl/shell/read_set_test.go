package shell

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A saved database connects each relation when a statement first names it. What
// that takes is no part of the statement, whose reads are its own columns in the
// database it names.
func TestReadSetIsTheStatementsOwn(t *testing.T) {
	h := graphHost(t)
	for _, path := range []string{mainPath, "/db/peer.db"} {
		s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h}, path, false)
		testutil.FailErr(t, "create "+path, err)
		testutil.FailErr(t, "close "+path, s.close(t.Context()))
	}
	r, err := OpenReader(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
	testutil.FailErr(t, "open reader", err)
	defer r.Close()
	attach, err := r.Execute("ATTACH DATABASE ? AS peer", Parameters{Positional: []any{"/db/peer.db"}})
	testutil.FailErr(t, "attach peer", err)
	testutil.FailErr(t, "finish attach", attach.Close())

	objects, err := schema.Objects()
	testutil.FailErr(t, "load workspace schema", err)
	for _, object := range objects {
		if object.Kind != schema.Graph && object.Kind != schema.Record {
			continue
		}
		column := object.Columns[len(object.Columns)-1].Name
		for _, alias := range []string{"peer", "main"} {
			prepared, err := r.Prepare(`SELECT "` + column + `" FROM ` + alias + "." + object.Name)
			testutil.FailErr(t, "prepare a read of "+alias+"."+object.Name, err)
			want := []PlanRead{{Schema: alias, Relation: object.Name, Column: column}}
			if got := prepared.Facts().Reads; !slices.Equal(got, want) {
				t.Errorf("reads of %s.%s = %v, want %v", alias, object.Name, got, want)
			}
		}
	}
}
