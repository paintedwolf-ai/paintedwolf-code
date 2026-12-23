package portablepython

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

// recordRun is the Python side of record writes over a real database folder.
type recordRun struct {
	bench  *recordcommitstest.Bench
	dir    *workspace.Directory
	broker shell.Broker
	public string
}

type recordRunRegistry struct{ workspace.Inventory }

func (r *recordRunRegistry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(r.Inventory)
}

type recordRunBroker struct {
	shell.Broker
	bench *recordcommitstest.Bench
}

func (b recordRunBroker) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	lease, err := b.Broker.Open(ctx, operand, readonly)
	if err == nil && lease.Records {
		lease.RecordReaders = b.bench.Readers()
	}
	return lease, err
}

type noClose struct{}

func (noClose) Close() error { return nil }

func (r *recordRun) HoldRoot(ctx context.Context, _, rootID string) (recordcommits.HeldRoot, error) {
	return r.dir.HoldRoot(ctx, rootID)
}

func newRecordRun(t *testing.T) *recordRun {
	t.Helper()
	r := &recordRun{bench: recordcommitstest.New(t, "s"), dir: workspace.NewDirectory(t.TempDir(), nil), public: t.TempDir()}
	t.Cleanup(func() { testutil.FailErr(t, "close directory", r.dir.Close()) })
	r.bench.Roots = r
	r.bench.Open()
	registry := &recordRunRegistry{workspace.Inventory{
		Scope: workspace.Scope{Project: "p", Session: "s", Actor: "agent"},
		Roots: []workspace.Root{{ID: "a", Label: "one", Authority: "v1", Visible: true}},
	}}
	frame, err := r.dir.Capture(t.Context(), registry, registry.Scope)
	testutil.FailErr(t, "capture", err)
	broker, err := frame.StoredBroker(r.public, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return emptySource{}, noClose{}, nil
	})
	testutil.FailErr(t, "broker", err)
	r.broker = recordRunBroker{broker, r.bench}
	return r
}

type emptySource struct{}

func (emptySource) Load(ctx context.Context, _ []string) (relation.Snapshot, error) {
	return relation.Snapshot{}, ctx.Err()
}

// call is one Python run that sends each statement on its own connection.
func (r *recordRun) call(t *testing.T, root, operation string, connections ...[]string) recordcommitstest.Report {
	t.Helper()
	p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}
	s := newWorkspaceSession(context.Background(), Databases{
		Namespace: "db", Order: []string{workspace.RecordsName, "one.db"},
		Roots:  map[string]string{workspace.RecordsName: filepath.Join(r.public, workspace.RecordsName), "one.db": filepath.Join(r.public, "one.db")},
		Broker: r.broker, Budget: p, Validate: func(ctx context.Context) error { return ctx.Err() }, Refusal: testRefusal,
		OperationID: operation, ToolCallID: "call-" + operation,
		RecordRequests: &shell.RecordRequestHost{Store: r.bench.Store, SessionID: "s", Principal: "worker", WritableRecords: recordcommitstest.Specs(), IDMinter: r.bench.Mint},
	}, pythonruntime.NewStopLatch(nil), p)
	if s == nil {
		t.Fatal("no Python database session")
	}
	var err error
	for _, statements := range connections {
		reply, _, connectErr := s.handle(workspaceRequestFrame{Action: "connect", Root: "$db/" + root})
		if err = errors.Join(err, connectErr); connectErr != nil {
			break
		}
		for _, text := range statements {
			_, _, stepErr := s.handle(workspaceRequestFrame{Action: "execute", Connection: reply.Connection, SQL: text})
			if err = errors.Join(err, stepErr); stepErr != nil {
				break
			}
		}
		_, _, closeErr := s.handle(workspaceRequestFrame{Action: "close", Connection: reply.Connection})
		err = errors.Join(err, closeErr)
	}
	err = errors.Join(err, (&workspaceDevice{session: s}).close(context.Background()))
	return recordcommitstest.Report{Err: err, Uncertain: shell.Kind(err) == shell.Uncertain}
}

func pythonStatements(schema, row string, parts recordcommitstest.Parts) []string {
	out := []string{"BEGIN"}
	if parts.Commit {
		out = append(out, "INSERT INTO "+schema+"shared_findings(summary, body) VALUES ('"+row+"', 'b')")
	}
	if parts.End {
		out = append(out, "INSERT INTO "+schema+"host_resources(name) VALUES ('"+row+"')")
	}
	return append(out, "COMMIT")
}

func TestRecordCommitsPythonMatrix(t *testing.T) {
	r := newRecordRun(t)
	recordcommitstest.Matrix(t, r.bench, recordcommitstest.Surface{Call: func(operation, row string, parts recordcommitstest.Parts) recordcommitstest.Report {
		return r.call(t, workspace.RecordsName, operation, pythonStatements("", row, parts))
	}})
}

// Python opens roots read-only, so a commit that reaches records through a root
// is refused whole.
func TestRecordCommitsPythonCannotWriteThroughARoot(t *testing.T) {
	r := newRecordRun(t)
	attach := "ATTACH '$db/" + workspace.RecordsName + "' AS records"
	for _, parts := range recordcommitstest.AllParts {
		operation := "attached " + parts.String()
		r.bench.RequireNothing(t, operation, r.call(t, "one.db", operation, append([]string{attach}, pythonStatements("records.", operation, parts)...)))
	}
}

// Closing a connection does not end the run: requests that wait for its end
// stay until the device closes.
func TestRecordCommitsPythonConnectionsShareOneCall(t *testing.T) {
	r := newRecordRun(t)
	end := recordcommitstest.Parts{End: true}
	report := r.call(t, workspace.RecordsName, "op", pythonStatements("", "one", end), pythonStatements("", "two", end))
	testutil.FailErr(t, "two connections", report.Err)
	if got := r.bench.Effects(recordcommitstest.Resources, "op"); len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Fatalf("applied %v", got)
	}
}
