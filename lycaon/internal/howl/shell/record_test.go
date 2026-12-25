package shell

import (
	"bytes"
	"context"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// countingReaders binds every reader slot to one that returns no rows.
func countingReaders(calls *int) *recordrelations.Readers {
	readers := &recordrelations.Readers{}
	v := reflect.ValueOf(readers).Elem()
	for i := range v.NumField() {
		f := v.Field(i)
		if f.Type().Out(0).Kind() != reflect.Slice {
			continue
		}
		f.Set(reflect.MakeFunc(f.Type(), func([]reflect.Value) []reflect.Value {
			*calls++
			return []reflect.Value{reflect.Zero(f.Type().Out(0)), reflect.Zero(f.Type().Out(1)), reflect.Zero(f.Type().Out(2))}
		}))
	}
	return readers
}

// A root database lists, describes and plans its record relations without
// calling a reader; only a read does.
func TestRootRecordMetadataCallsNoReader(t *testing.T) {
	h := graphHost(t)
	calls := 0
	h.records = countingReaders(&calls)
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		r, err := Run(t.Context(), Invocation{Args: args, Broker: h, Budget: h, OperationID: "records", AdmitWrite: func(context.Context, Write) error { return nil }, Stdout: &out, Stderr: io.Discard})
		if err != nil || r.Status != 0 {
			t.Fatalf("%v: status %d err %v", args, r.Status, err)
		}
		return out.String()
	}
	tables := strings.Fields(run(mainPath, ".tables"))
	var roots []recordrelations.Relation
	catalog, err := recordrelations.Load()
	testutil.FailErr(t, "load catalog", err)
	for _, name := range catalog.Names() {
		rel, _ := recordrelations.Lookup(string(name))
		if rel.Database != recordrelations.RootDatabase {
			continue
		}
		roots = append(roots, rel)
		name := string(rel.Name)
		if !contains(tables, name) {
			t.Errorf(".tables omits %s", name)
		}
		if !strings.HasPrefix(run(mainPath, ".schema "+name), "CREATE TABLE "+name+"(") {
			t.Errorf(".schema %s is not its logical declaration", name)
		}
		if got := strings.Count(run(mainPath, "PRAGMA table_info("+name+")"), "\n"); got != len(rel.Columns) {
			t.Errorf("table_info(%s) has %d rows, want %d", name, got, len(rel.Columns))
		}
		run(mainPath, "EXPLAIN QUERY PLAN SELECT * FROM "+name)
	}
	if len(roots) == 0 || calls != 0 {
		t.Fatalf("root relations %d, metadata reader calls %d", len(roots), calls)
	}
	run(mainPath, "SELECT count(*) FROM "+string(roots[0].Name))
	if calls != 1 {
		t.Fatalf("a read made %d reader calls", calls)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
