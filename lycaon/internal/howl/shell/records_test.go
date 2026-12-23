package shell

import (
	"bytes"
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/testutil"
)

const recordsPath = "/db/records.db"

// recordsHost serves the records entry beside the fixture roots: a
// memory-only, read-only lease with no source.
type recordsHost struct{ *testHost }

func (h recordsHost) Open(ctx context.Context, op string, ro bool) (*Lease, error) {
	if op != recordsPath {
		return h.testHost.Open(ctx, op, ro)
	}
	h.holds++
	valid := func(ctx context.Context, id string) error {
		return h.Guard(ctx, []string{id}, func() error { return nil })
	}
	return &Lease{RootID: "records", New: true, Memory: true, ReadOnly: true, Records: true, Authorize: valid,
		Validate: func(ctx context.Context) error { return valid(ctx, "records") }, Close: func() error { h.holds--; return nil }}, nil
}

// The records entry bears no source relations. A source read SQLite leaves
// unqualified resolves only to the roots, whichever side holds the entry.
func TestRecordsAttachmentBearsNoSourceRelations(t *testing.T) {
	h := graphHost(t)
	want := "1\n"
	for _, c := range []struct{ main, sql string }{
		{mainPath, "SELECT count(*) FROM calls"},
		{mainPath, "ATTACH '" + recordsPath + "' AS records; SELECT count(*) FROM calls"},
		{mainPath, "ATTACH '" + recordsPath + "' AS records; SELECT count(*) FROM main.calls"},
		{recordsPath, "ATTACH '" + mainPath + "' AS peer; SELECT count(*) FROM calls"},
		{recordsPath, "ATTACH '" + mainPath + "' AS peer; SELECT count(*) FROM peer.calls"},
	} {
		var out, stderr bytes.Buffer
		r, err := Run(t.Context(), Invocation{Args: []string{"-readonly", c.main, c.sql}, Broker: recordsHost{h}, Budget: h, OperationID: "records", Stdout: &out, Stderr: &stderr})
		if err != nil || r.Status != 0 || out.String() != want {
			t.Fatalf("%s: %s got %+v %v stdout=%q stderr=%q", c.main, c.sql, r, err, out.String(), stderr.String())
		}
	}
}

// A host relation's name is reserved in every database, and the refusal of a
// new object says which relation holds it.
func TestNewObjectsMayNotTakeARecordRelationName(t *testing.T) {
	records, err := schema.Records()
	testutil.FailErr(t, "record relations", err)
	h := graphHost(t)
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE saved(i)")
	for _, relation := range records {
		for _, create := range []string{
			"CREATE TABLE " + relation.Name + "(i)", "CREATE TEMP TABLE " + relation.Name + "(i)",
			"CREATE VIEW " + relation.Name + " AS SELECT 1", "CREATE TEMP VIEW " + relation.Name + " AS SELECT 1",
			"CREATE INDEX " + relation.Name + " ON saved(i)",
		} {
			var out, stderr bytes.Buffer
			_, err := Run(t.Context(), Invocation{Args: []string{mainPath, create}, Broker: h, Budget: h, OperationID: create, Stdout: &out, Stderr: &stderr,
				AdmitWrite: func(context.Context, Write) error { return nil }})
			if name, ok := RecordsReservedName(err); Kind(err) != Admission || !ok || name != relation.Name {
				t.Errorf("%s: kind %s, reserved name %q (%v)", create, Kind(err), name, err)
			}
		}
	}
}
