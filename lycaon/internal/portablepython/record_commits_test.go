package portablepython

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
		lease.RecordReaders, lease.Reach = b.bench.Readers(), recordcommitstest.Reach("s")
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
		Broker: r.broker, Budget: p, Validate: func(ctx context.Context, _ ...string) error { return ctx.Err() }, Refusal: testRefusal,
		OperationID: operation, ToolCallID: "call-" + operation,
		RecordRequests: &shell.RecordRequestHost{Store: r.bench.Store, SessionID: "s", Principal: "worker", Context: recordrelations.WriteContextForegroundPython, Mode: recordrelations.WriteModeNormal, Relations: recordcommitstest.Relations(), IDMinter: r.bench.Mint},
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
	err = errors.Join(err, (&workspaceDevice{session: s}).end(context.Background()))
	return recordcommitstest.Report{Err: err, Uncertain: shell.Kind(err) == shell.Uncertain}
}

func TestRecordCommitsPythonMatrix(t *testing.T) {
	r := newRecordRun(t)
	recordcommitstest.Matrix(t, r.bench, recordcommitstest.Surface{Call: func(operation, row string, parts recordcommitstest.Parts) recordcommitstest.Report {
		return r.call(t, workspace.RecordsName, operation, parts.Statements("", row))
	}})
}

// Python opens roots read-only, so a commit that reaches records through a root
// is refused whole.
func TestRecordCommitsPythonCannotWriteThroughARoot(t *testing.T) {
	r := newRecordRun(t)
	attach := "ATTACH '$db/" + workspace.RecordsName + "' AS records"
	for _, parts := range recordcommitstest.AllParts() {
		operation := "attached " + parts.String()
		r.bench.RequireNothing(t, operation, r.call(t, "one.db", operation, append([]string{attach}, parts.Statements("records.", operation)...)))
	}
}

// Closing a connection does not end the run: requests that wait for its end
// stay until the device closes.
func TestRecordCommitsPythonConnectionsShareOneCall(t *testing.T) {
	r := newRecordRun(t)
	end := recordcommitstest.Parts{End: true}
	report := r.call(t, workspace.RecordsName, "op", end.Statements("", "one"), end.Statements("", "two"))
	testutil.FailErr(t, "two connections", report.Err)
	if got := r.bench.Effects(recordcommitstest.Resources, "op"); len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Fatalf("applied %v", got)
	}
}

type fakeReservationService struct{}

func (fakeReservationService) Act(recordrelations.WriteRequest) (recordcommits.Act, error) {
	return recordcommits.Act{Args: map[string]any{}}, nil
}

func (fakeReservationService) Validate(context.Context, *sql.Tx, recordcommits.Commit, recordcommits.Owed, []recordrelations.WriteRequest) error {
	return nil
}

func (fakeReservationService) Apply(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, reqs []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	out := make([]recordcommits.RowResult, len(reqs))
	for i, req := range reqs {
		path, _ := req.Values["path"].(string)
		switch path {
		case "src/a.go":
			out[i] = recordcommits.RowResult{Relation: recordrelations.PathReservations, RowID: path, Changed: false, Outcome: "blocked"}
		case "./src/c.go":
			out[i] = recordcommits.RowResult{Relation: recordrelations.PathReservations, RowID: "src/c.go", Changed: true, Outcome: "reserved_normalized"}
		default:
			out[i] = recordcommits.RowResult{Relation: recordrelations.PathReservations, RowID: path, Changed: true, Outcome: "reserved"}
		}
	}
	return out, nil
}

type reservationBroker struct {
	shell.Broker
	ops []string
}

func (b reservationBroker) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	lease, err := b.Broker.Open(ctx, operand, readonly)
	if err == nil && lease.Records {
		if lease.RecordReaders != nil {
			lease.RecordReaders.PathReservations = func(context.Context, recordrelations.Request) ([]recordrelations.PathReservationsRow, []recordrelations.Incomplete, error) {
				return nil, nil, nil
			}
		}
		if lease.Reach != nil {
			lease.Reach.Topology.IsWorker = true
			lease.Reach.Topology.LegID = "leg-1"
			lease.Reach.Topology.WorkerID = "worker-1"
			lease.Reach.Topology.JobID = "job-1"
			for _, op := range b.ops {
				lease.Reach.WriteOperations[op] = true
			}
		}
	}
	return lease, nil
}

// Python writes settled through workspaceDevice.end preserve their outcome
// notices in recordcommits.Store.CallOutcomeNotices so tool-result feedback
// renders blocked and normalized paths once without touching stdout.
func TestPythonWorkspaceDeviceCollectsOutcomeNotices(t *testing.T) {
	r := newRecordRun(t)
	rel, ok := recordrelations.Lookup(string(recordrelations.PathReservations))
	if !ok {
		t.Fatal("path_reservations relation not found")
	}
	var opIDs []string
	for _, op := range rel.Write.Operations {
		opIDs = append(opIDs, op.ID)
		if !r.bench.Store.Serves(op.Service) {
			testutil.FailErr(t, "bind "+op.Service, r.bench.Store.Bind(op.Service, fakeReservationService{}))
		}
	}

	var gotRes recordcommits.CallOutcomeNoticesResult
	p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}
	s := newWorkspaceSession(context.Background(), Databases{
		Namespace: "db", Order: []string{workspace.RecordsName},
		Roots:  map[string]string{workspace.RecordsName: filepath.Join(r.public, workspace.RecordsName)},
		Broker: reservationBroker{Broker: r.broker, ops: opIDs}, Budget: p, Validate: func(ctx context.Context, _ ...string) error { return ctx.Err() }, Refusal: testRefusal,
		OperationID: "py-reserve", ToolCallID: "call-py-reserve",
		RecordRequests: &shell.RecordRequestHost{
			Store: r.bench.Store, SessionID: "s", Principal: "worker",
			Context: recordrelations.WriteContextForegroundPython, Mode: recordrelations.WriteModeNormal,
			Relations: []recordrelations.Relation{rel}, IDMinter: r.bench.Mint,
			OnOutcomeNotices: func(res recordcommits.CallOutcomeNoticesResult) { gotRes = res },
		},
	}, pythonruntime.NewStopLatch(nil), p)
	if s == nil {
		t.Fatal("no Python database session")
	}
	dev := &workspaceDevice{session: s}
	defer func() { _ = dev.end(context.Background()) }()
	reply, _, err := s.handle(workspaceRequestFrame{Action: "connect", Root: "$db/" + workspace.RecordsName})
	testutil.FailErr(t, "connect", err)
	for _, sqlText := range []string{
		"BEGIN",
		"INSERT INTO path_reservations(path) VALUES ('src/b.go'), ('src/a.go'), ('./src/c.go')",
		"COMMIT",
	} {
		_, _, err = s.handle(workspaceRequestFrame{
			Action: "execute", Connection: reply.Connection,
			SQL: sqlText,
		})
		testutil.FailErr(t, "execute "+sqlText, err)
	}
	_, _, err = s.handle(workspaceRequestFrame{Action: "close", Connection: reply.Connection})
	testutil.FailErr(t, "close conn", err)
	testutil.FailErr(t, "close device", dev.end(context.Background()))

	if gotRes.State != recordcommits.OutcomeNoticesPresent {
		t.Fatalf("CallOutcomeNotices state = %v, want OutcomeNoticesPresent", gotRes.State)
	}
	facts := make([]guidance.RecordOutcomeNotice, len(gotRes.Notices))
	for i, n := range gotRes.Notices {
		facts[i] = guidance.RecordOutcomeNotice{Relation: n.Relation, RowID: n.RowID, Outcome: n.Outcome}
	}
	got := guidance.RenderRecordOutcomeNotices(facts)
	want := []string{
		"path_reservations src/a.go: held by another worker; not reserved",
		"path_reservations src/c.go: stored under normalized path",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Python rendered notices = %#v, want %#v", got, want)
	}
}
