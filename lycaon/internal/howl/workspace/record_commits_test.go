package workspace_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

// recordWorld is a set of sessions, each with its own folder of root files,
// over one main database.
type recordWorld struct {
	t      *testing.T
	bench  *recordcommitstest.Bench
	views  map[string]*recordView
	public string
}

type recordView struct {
	private string
	dir     *workspace.Directory
	frame   *workspace.Frame
}

// recordBroker counts root commits as durable steps and serves record rows.
type recordBroker struct {
	shell.Broker
	bench   *recordcommitstest.Bench
	session string
}

func (b recordBroker) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	lease, err := b.Broker.Open(ctx, operand, readonly)
	if err != nil {
		return nil, err
	}
	lease.Reach = recordcommitstest.Reach(b.session)
	if lease.Records {
		lease.RecordReaders = b.bench.Readers()
	}
	if publish := lease.Publish; publish != nil {
		lease.Publish = func(ctx context.Context, n int64, commit func() error) error {
			return b.bench.Faults.Step(func() error { return publish(ctx, n, commit) })
		}
	}
	return lease, nil
}

func newRecordWorld(t *testing.T, sessions ...string) *recordWorld {
	t.Helper()
	w := &recordWorld{t: t, bench: recordcommitstest.New(t, sessions...), views: map[string]*recordView{}, public: t.TempDir()}
	w.bench.Roots = w
	w.bench.Open()
	for _, id := range sessions {
		r := roots(root("a", "one"), root("b", "two"))
		r.Scope.Session = id
		v := &recordView{private: t.TempDir()}
		v.dir = workspace.NewDirectory(v.private, nil)
		t.Cleanup(func() { testutil.FailErr(t, "close directory", v.dir.Close()) })
		var err error
		v.frame, err = v.dir.Capture(t.Context(), r, r.Scope)
		testutil.FailErr(t, "capture", err)
		w.views[id] = v
		for _, name := range []string{"one", "two"} {
			testutil.FailErr(t, "create root", w.run(id, name, "setup-"+name, "CREATE TABLE log(op TEXT)").Err)
		}
	}
	return w
}

func (w *recordWorld) HoldRoot(ctx context.Context, session, rootID string) (recordcommits.HeldRoot, error) {
	return w.views[session].dir.HoldRoot(ctx, rootID)
}

func (w *recordWorld) requests(session string) *shell.RecordRequestHost {
	return &shell.RecordRequestHost{Store: w.bench.Store, SessionID: session, Principal: "worker", Context: recordrelations.WriteContextForegroundSQLite, Mode: recordrelations.WriteModeNormal, Relations: recordcommitstest.Relations(), IDMinter: w.bench.Mint}
}

func (w *recordWorld) invocation(session, name, operation, text string, records *shell.RecordRequests) shell.Invocation {
	broker, err := w.views[session].frame.StoredBroker(w.public, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return fakeSource{}, closer(func() error { return nil }), nil
	})
	if err != nil {
		w.t.Errorf("broker: %v", err)
	}
	if name != "records" {
		text = "ATTACH '" + filepath.Join(w.public, workspace.RecordsName) + "' AS records; " + text
	}
	return shell.Invocation{
		Args: []string{filepath.Join(w.public, name+".db"), text}, Broker: recordBroker{broker, w.bench, session}, Budget: reviewBudget{},
		OperationID: operation, Records: records, AdmitWrite: func(context.Context, shell.Write) error { return nil },
	}
}

// run is one tool call that runs one program.
func (w *recordWorld) run(session, name, operation, text string) recordcommitstest.Report {
	records := w.requests(session).Begin("call-" + operation)
	res, err := shell.Run(context.Background(), w.invocation(session, name, operation, text, records))
	_, endErr := records.End(context.Background())
	err = errors.Join(err, endErr)
	return recordcommitstest.Report{Err: err, Uncertain: shell.Kind(err) == shell.Uncertain, Confirmed: res.Confirmed()}
}

func (w *recordWorld) rootPath(session, name string) string {
	entry, err := w.views[session].frame.Lookup(name + ".db")
	testutil.FailErr(w.t, "look up root", err)
	return filepath.Join(w.views[session].private, entry.Key+".sqlite")
}

// logged counts an operation's rows in the root file.
func (w *recordWorld) logged(session, name, operation string) int {
	w.t.Helper()
	db, err := sql.Open("sqlite", "file:"+w.rootPath(session, name)+"?mode=ro")
	testutil.FailErr(w.t, "open root", err)
	defer func() { _ = db.Close() }()
	var n int
	testutil.FailErr(w.t, "count root rows", db.QueryRowContext(w.t.Context(), "SELECT count(*) FROM log WHERE op=?", operation).Scan(&n))
	return n
}

func logRow(operation string) string { return "INSERT INTO log VALUES ('" + operation + "')" }

func (w *recordWorld) changedRoot(session, name string) recordcommitstest.Surface {
	return recordcommitstest.Surface{
		Call: func(operation, row string, parts recordcommitstest.Parts) recordcommitstest.Report {
			return w.run(session, name, operation, parts.SQL("records.", row, logRow(operation)))
		},
		RootRows: func(operation string) int { return w.logged(session, name, operation) },
	}
}

func TestRecordCommitsShellMatrix(t *testing.T) {
	t.Run("records only", func(t *testing.T) {
		w := newRecordWorld(t, "s")
		recordcommitstest.Matrix(t, w.bench, recordcommitstest.Surface{Call: func(operation, row string, parts recordcommitstest.Parts) recordcommitstest.Report {
			return w.run("s", "records", operation, parts.SQL("", row))
		}})
	})
	t.Run("unchanged root", func(t *testing.T) {
		w := newRecordWorld(t, "s")
		recordcommitstest.Matrix(t, w.bench, recordcommitstest.Surface{Call: func(operation, row string, parts recordcommitstest.Parts) recordcommitstest.Report {
			return w.run("s", "one", operation, parts.SQL("records.", row))
		}})
	})
	t.Run("changed root", func(t *testing.T) {
		w := newRecordWorld(t, "s")
		recordcommitstest.Matrix(t, w.bench, w.changedRoot("s", "one"))
	})
}

var bothParts = recordcommitstest.Parts{Commit: true, End: true}

// interrupted leaves a root commit made and its record unsettled.
func (w *recordWorld) interrupted(t *testing.T, operation string) {
	t.Helper()
	// Prepare is the first step and the root's commit the second.
	w.bench.Faults.Arm(2, recordcommitstest.CrashAfter)
	r := w.changedRoot("s", "one").Call(operation, operation, bothParts)
	w.bench.Open()
	if !r.Uncertain || w.logged("s", "one", operation) != 1 || !slices.Equal(w.bench.Unsettled(), []string{"prepared:"}) {
		t.Fatalf("report %+v, root rows %d, records %v", r, w.logged("s", "one", operation), w.bench.Unsettled())
	}
}

func (w *recordWorld) applied(operation string) [2]int {
	return [2]int{len(w.bench.Effects(recordcommitstest.Findings, operation)), len(w.bench.Effects(recordcommitstest.Resources, operation))}
}

// A record whose root cannot answer is set aside with its reason, holds no
// other write, and settles once the root is back.
func TestRecordCommitsWaitForAMissingRoot(t *testing.T) {
	w := newRecordWorld(t, "s")
	w.interrupted(t, "lost")
	path := w.rootPath("s", "one")
	testutil.FailErr(t, "move root away", os.Rename(path, path+".away"))
	testutil.FailErr(t, "recover", w.bench.Store.RecoverAll(t.Context()))
	if got := w.bench.Unsettled(); !slices.Equal(got, []string{"prepared:root_unavailable"}) || w.applied("lost") != [2]int{} {
		t.Fatalf("records %v, applied %v", got, w.applied("lost"))
	}
	testutil.FailErr(t, "unrelated write", w.changedRoot("s", "two").Call("other", "other", bothParts).Err)
	testutil.FailErr(t, "return root", os.Rename(path+".away", path))
	testutil.FailErr(t, "recover again", w.bench.Store.RecoverAll(t.Context()))
	if got := w.bench.Unsettled(); len(got) != 0 || w.applied("lost") != [2]int{1, 1} {
		t.Fatalf("records %v, applied %v", got, w.applied("lost"))
	}
}

// A root file with another history proves nothing about the commit, so the
// record stays until a person discards it.
func TestRecordCommitsNeverTrustAReplacedRoot(t *testing.T) {
	w := newRecordWorld(t, "s")
	path := w.rootPath("s", "one")
	before, err := os.ReadFile(path)
	testutil.FailErr(t, "copy root", err)
	testutil.FailErr(t, "advance root", w.run("s", "one", "advance", logRow("advance")).Err)
	w.interrupted(t, "replaced")
	testutil.FailErr(t, "replace root", os.WriteFile(path, before, 0o600))
	for range 2 {
		testutil.FailErr(t, "recover", w.bench.Store.RecoverAll(t.Context()))
		if got := w.bench.Unsettled(); !slices.Equal(got, []string{"prepared:root_replaced"}) || w.applied("replaced") != [2]int{} {
			t.Fatalf("records %v, applied %v", got, w.applied("replaced"))
		}
	}
	key := recordcommits.Key{SessionID: "s", OperationID: "replaced", Position: 1}
	settled, err := w.bench.Store.Discard(t.Context(), key, "person")
	testutil.FailErr(t, "discard", err)
	if settled.CommitOutcome.Status != recordcommits.StatusDiscarded || settled.EndOutcome.By != "person" || len(w.bench.Unsettled()) != 0 {
		t.Fatalf("discarded record %+v", settled)
	}
	testutil.FailErr(t, "recover after discard", w.bench.Store.RecoverAll(t.Context()))
	if w.applied("replaced") != [2]int{} {
		t.Fatalf("a discarded record applied %v", w.applied("replaced"))
	}
	if _, err := w.bench.Store.Discard(t.Context(), key, "person"); !errors.Is(err, recordcommits.ErrNotSetAside) {
		t.Fatalf("second discard: %v", err)
	}
}

// Recovery leaves the end part of a running call alone and settles it once the
// host run that made it is over.
func TestRecordCommitsEndPartBelongsToItsCall(t *testing.T) {
	w := newRecordWorld(t, "s")
	call := func(operation string) *shell.RecordRequests {
		records := w.requests("s").Begin("call-" + operation)
		_, err := shell.Run(t.Context(), w.invocation("s", "one", operation, bothParts.SQL("records.", operation, logRow(operation)), records))
		testutil.FailErr(t, operation, err)
		return records
	}
	live := call("live")
	testutil.FailErr(t, "recover beside a running call", w.bench.Store.RecoverAll(t.Context()))
	testutil.FailErr(t, "write beside a running call", w.changedRoot("s", "two").Call("beside", "beside", bothParts).Err)
	if got := w.applied("live"); got != [2]int{1, 0} {
		t.Fatalf("a running call's parts applied %v", got)
	}
	_, err := live.End(t.Context())
	testutil.FailErr(t, "end", err)
	if got := w.applied("live"); got != [2]int{1, 1} {
		t.Fatalf("an ended call's parts applied %v", got)
	}

	call("ended")
	w.bench.Open()
	testutil.FailErr(t, "recover after a restart", w.bench.Store.RecoverAll(t.Context()))
	if got := w.applied("ended"); got != [2]int{1, 1} {
		t.Fatalf("a dead run's parts applied %v", got)
	}
}

// Writers and recoverers over two roots in each of two sessions never wait for
// each other in a circle, and every acknowledged commit applies once.
func TestRecordCommitsTwoSessionsTwoRoots(t *testing.T) {
	w := newRecordWorld(t, "s1", "s2")
	w.bench.After = recordcommitstest.Never
	w.bench.Open()
	type write struct{ session, name, operation string }
	var writes []write
	for _, session := range []string{"s1", "s2"} {
		for _, name := range []string{"one", "two"} {
			for i := range 3 {
				writes = append(writes, write{session, name, fmt.Sprintf("%s-%s-%d", session, name, i)})
			}
		}
	}
	reports := make([]recordcommitstest.Report, len(writes))
	var group sync.WaitGroup
	for i, c := range writes {
		group.Go(func() {
			reports[i] = w.run(c.session, c.name, c.operation, bothParts.SQL("records.", c.operation, logRow(c.operation)))
		})
		group.Go(func() {
			if err := w.bench.Store.RecoverAll(context.Background()); err != nil {
				t.Errorf("recover: %v", err)
			}
		})
	}
	group.Wait()
	testutil.FailErr(t, "recover at rest", w.bench.Store.RecoverAll(t.Context()))
	for i, c := range writes {
		rows := w.logged(c.session, c.name, c.operation)
		if got := w.applied(c.operation); got != [2]int{rows, rows} || rows > 1 || reports[i].Err == nil && rows != 1 {
			t.Fatalf("%s: root rows %d, applied %v, report %+v", c.operation, rows, got, reports[i])
		}
	}
	if left := w.bench.Unsettled(); len(left) != 0 {
		t.Fatalf("unsettled %v", left)
	}
}
