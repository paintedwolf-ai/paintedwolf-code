package shell

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/recordrelations"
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
	return &Lease{RootID: "records", New: true, Memory: true, ReadOnly: true, Records: true,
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

func TestRecordReaderFailureSurfacesRealReason(t *testing.T) {
	t.Run("host error reaches caller", func(t *testing.T) {
		h := graphHost(t)
		h.records = &recordrelations.Readers{
			SourceFiles: func(context.Context, recordrelations.Request) ([]recordrelations.SourceFilesRow, []recordrelations.Incomplete, error) {
				return nil, nil, errors.New("source_files: ledger snapshot closed")
			},
		}
		_, err := Run(t.Context(), Invocation{
			Args:   []string{"-readonly", mainPath, "SELECT path FROM source_files"},
			Broker: h,
			Budget: h,
		})
		if err == nil {
			t.Fatal("expected error from failing record reader")
		}
		if Kind(err) != Execution {
			t.Fatalf("Kind(err) = %s, want %s", Kind(err), Execution)
		}
		if !strings.Contains(err.Error(), "source_files: ledger snapshot closed") {
			t.Fatalf("err.Error() = %q, want underlying reader reason", err.Error())
		}
	})

	t.Run("raw sqlite error stays withheld", func(t *testing.T) {
		h := graphHost(t)
		h.records = &recordrelations.Readers{
			SourceFiles: func(context.Context, recordrelations.Request) ([]recordrelations.SourceFilesRow, []recordrelations.Incomplete, error) {
				return nil, nil, &sqlite.Error{}
			},
		}
		_, err := Run(t.Context(), Invocation{
			Args:   []string{"-readonly", mainPath, "SELECT path FROM source_files"},
			Broker: h,
			Budget: h,
		})
		if err == nil {
			t.Fatal("expected error from failing record reader")
		}
		if err.Error() != "statement 1: execution" {
			t.Fatalf("err.Error() = %q, want opaque statement 1: execution for raw sqlite error", err.Error())
		}
	})
}
