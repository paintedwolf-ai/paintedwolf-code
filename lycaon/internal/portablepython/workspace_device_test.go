package portablepython

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	w "github.com/tetratelabs/wazero/experimental/sys"
)

type deviceProbe struct {
	pythonruntime.OperationObserver
	held, leases atomic.Int64
	budget       int64
	invalid      atomic.Bool
	entered      chan struct{}
	responses    int
	charge       uint64
}

func (p *deviceProbe) RecordOutcome(_ context.Context, _ string, out pythonruntime.OperationOutcome) {
	if out.BytesTransferred > 0 {
		p.responses++
		p.charge += out.HostWorkCharged
	}
}
func (p *deviceProbe) Reserve(ctx context.Context, _ string, n int64) (func(), error) {
	if p.held.Add(n) > p.budget {
		p.held.Add(-n)
		return nil, errWorkspace
	}
	return func() { p.held.Add(-n) }, nil
}
func (p *deviceProbe) Load(ctx context.Context, _ []string) (relation.Snapshot, error) {
	close(p.entered)
	<-ctx.Done()
	return relation.Snapshot{}, ctx.Err()
}
func (p *deviceProbe) Guard(ctx context.Context, _ []string, send func() error) error {
	if p.invalid.Load() {
		return errors.New("expired")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return send()
}
func (p *deviceProbe) Open(ctx context.Context, path string, ro bool) (*shell.Lease, error) {
	if !ro || path != "private" {
		return nil, errWorkspace
	}
	p.leases.Add(1)
	return &shell.Lease{RootID: "root", New: true, ReadOnly: true, Memory: true, Source: p,
		Validate:  func(ctx context.Context, _ ...string) error { return ctx.Err() },
		Authorize: func(ctx context.Context, id string) error { return ctx.Err() },
		Close:     func() error { p.leases.Add(-1); return nil }}, nil
}

func newDeviceProbe(t *testing.T) (*workspaceDevice, *deviceProbe) {
	t.Helper()
	p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}
	s := newWorkspaceSession(t.Context(), Databases{Namespace: "db", Order: []string{"src.db"}, Roots: map[string]string{"src.db": "private"}, Broker: p, Budget: p, Validate: func(ctx context.Context, _ ...string) error { return ctx.Err() }, Refusal: testRefusal}, pythonruntime.NewStopLatch(nil), p)
	d := &workspaceDevice{session: s}
	t.Cleanup(func() {
		_ = d.end()
		d.session.closeStages()
		d.session.cancel()
		if p.held.Load() != 0 || p.leases.Load() != 0 {
			t.Errorf("retained bytes=%d leases=%d", p.held.Load(), p.leases.Load())
		}
	})
	return d, p
}
func pendingFrame(t *testing.T, d *workspaceDevice, body map[string]any) w.File {
	t.Helper()
	b, err := json.Marshal(body)
	testutil.FailErr(t, "json.Marshal failed", err)
	f, errno := d.OpenFile("query", 0, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	if n, errno := f.Write(b); n != len(b) || errno != 0 {
		t.Fatal(n, errno)
	}
	return f
}
func TestWorkspaceDeviceBounds(t *testing.T) {
	d, p := newDeviceProbe(t)
	p.budget = 1
	if _, errno := d.OpenFile("query", 0, 0); errno == 0 || p.held.Load() != 0 {
		t.Fatal("admitted without budget")
	}
	p.budget = 64 << 20
	for _, name := range []string{"../query", "other/../query", "query/."} {
		if _, errno := d.OpenFile(name, 0, 0); errno == 0 {
			t.Fatal(name)
		}
	}
	f := pendingFrame(t, d, map[string]any{"action": "connect", "root": "@db/src.db"})
	if _, errno := f.Write(make([]byte, workspaceRequest)); errno != 0 {
		t.Fatal(errno)
	}
	if _, errno := f.Seek(0, io.SeekStart); errno != 0 {
		t.Fatal(errno)
	}
	refusal := make([]byte, 64)
	if n, errno := f.Read(refusal); errno != 0 || string(refusal[:n]) != limitReply || len(d.session.connections) != 0 {
		t.Fatalf("oversized frame: errno=%v reply=%s", errno, refusal[:n])
	}
	if errno := f.Close(); errno != 0 || p.held.Load() != 0 {
		t.Fatal("oversized frame retained")
	}
	for _, payload := range []string{
		`{"action":"execute","connection":"c","sql":"q","values":[],"named":{}}`,
		`{"action":"execute","connection":"c","sql":"q","values":[{"t":"n","v":null}]}`,
		`{"action":"execute","connection":"c","sql":"q","named":{"x":{"t":"n","v":""},"x":{"t":"i","v":"0"}}}`,
		`{"action":"execute","connection":"c","sql":"q","values":[{"t":"n","t":"i","v":"0"}]}`,
	} {
		if _, err := parseWorkspaceFrame([]byte(payload)); err == nil {
			t.Error(payload)
		}
	}
}

func TestWorkspaceDeviceRevocation(t *testing.T) {
	d, p := newDeviceProbe(t)
	s := d.session
	connReply, _, err := s.handle(workspaceRequestFrame{Action: "connect", Root: "$db/src.db"})
	if err != nil {
		testutil.FailErr(t, "s.handle failed", err)
	}
	execReply, _, err := s.handle(workspaceRequestFrame{Action: "execute", Connection: connReply.Connection, SQL: "VALUES(1),(2),(3)"})
	if err != nil {
		testutil.FailErr(t, "s.handle failed", err)
	}
	f := pendingFrame(t, d, map[string]any{"action": "fetch", "connection": connReply.Connection, "cursor": execReply.Cursor, "count": 2})
	if _, errno := f.Seek(0, io.SeekStart); errno != 0 {
		t.Fatal(errno)
	}
	var b [1]byte
	if n, errno := f.Read(b[:]); n != 1 || errno != 0 || p.charge < 3 || p.responses != 1 || s.usage.Rows != 2 {
		t.Fatalf("n=%d status=%v charge=%d usage=%+v", n, errno, p.charge, s.usage)
	}
	p.invalid.Store(true)
	b[0] = 0
	if n, errno := f.Read(b[:]); n != 0 || errno == 0 || b[0] != 0 {
		t.Fatal("continued after revocation")
	}
	if _, errno := f.Stat(); errno == 0 {
		t.Fatal("stale length")
	}
	if d.end() == nil {
		t.Fatal("accepted stale delivery")
	}
}

func TestWorkspaceDeviceStop(t *testing.T) {
	d, p := newDeviceProbe(t)
	s := d.session
	connReply, _, err := s.handle(workspaceRequestFrame{Action: "connect", Root: "$db/src.db"})
	if err != nil {
		testutil.FailErr(t, "s.handle failed", err)
	}
	f := pendingFrame(t, d, map[string]any{"action": "execute", "connection": connReply.Connection, "sql": "select path from calls"})
	done := make(chan struct{})
	go func() { defer close(done); _, _ = f.Seek(0, io.SeekStart) }()
	select {
	case <-p.entered:
	case <-done:
		t.Fatal("query never entered provider")
	}
	s.latch.Trigger(pythonruntime.TerminalStop{Code: policycode.PythonCancelled})
	<-done
	if n, errno := f.Read(make([]byte, 256)); n != 0 || errno == 0 {
		t.Fatal("published after stop")
	}
	if d.end() == nil {
		t.Fatal("cancelled query settled cleanly")
	}
}
