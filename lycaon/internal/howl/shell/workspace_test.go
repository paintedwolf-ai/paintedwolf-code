package shell

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

type testHost struct {
	ready   map[string]bool
	dir     string
	roots   map[string]string
	blocked map[string]bool
	holds   int
	bytes   int64
	loads   int
	facts   map[string][][]any
	records *recordrelations.Readers
	step    func() // called at every request the shell makes of its host
}

func (h *testHost) at() {
	if h.step != nil {
		h.step()
	}
}

func fixtureHost(t *testing.T) *testHost {
	t.Helper()
	h := &testHost{ready: map[string]bool{}, dir: t.TempDir(), roots: map[string]string{"/db/one.db": "rootA", "/db/peer.db": "rootB"}, blocked: map[string]bool{}, facts: map[string][][]any{}}
	t.Cleanup(func() {
		if h.holds != 0 || h.bytes != 0 {
			t.Errorf("leaked leases %d bytes %d", h.holds, h.bytes)
		}
	})
	return h
}
func (h *testHost) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	h.at()
	if n < 0 || n+h.bytes > 256<<20 {
		return nil, errors.New("memory limit")
	}
	h.bytes += n
	return func() { h.bytes -= n }, nil
}
func (h *testHost) Load(ctx context.Context, names []string) (relation.Snapshot, error) {
	h.at()
	h.loads++
	return relation.Snapshot{ID: "pinned", Tables: h.facts}, ctx.Err()
}
func (h *testHost) Guard(ctx context.Context, ids []string, publish func() error) error {
	h.at()
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if h.blocked[id] {
			return fail(UnknownObject, "root revoked")
		}
	}
	return publish()
}
func (h *testHost) Open(ctx context.Context, op string, ro bool) (*Lease, error) {
	id := h.roots[op]
	if id == "" || h.blocked[id] {
		return nil, fail(UnknownObject, "unknown root")
	}
	h.holds++
	valid := func(ctx context.Context, id string) error {
		return h.Guard(ctx, []string{id}, func() error { return nil })
	}
	return &Lease{Acquire: func(ctx context.Context) (func(), error) { h.at(); return func() {}, ctx.Err() }, Publish: func(ctx context.Context, n int64, commit func() error) error {
		h.at()
		defer h.at()
		return commit()
	}, New: !h.ready[id], Initialized: func(context.Context) error { h.ready[id] = true; return nil }, RootID: id, Path: filepath.Join(h.dir, id+" space.db"), ReadOnly: ro, Source: h, RecordReaders: h.records, Authorize: valid, Validate: func(ctx context.Context) error { return valid(ctx, id) }, Close: func() error { h.holds--; return nil }}, nil
}
func TestEmptyWorkspace(t *testing.T) {
	h := fixtureHost(t)
	in := Invocation{Broker: h, Budget: h}
	for _, ro := range []bool{true, false} {
		s, err := openWorkspace(t.Context(), in, "/db/one.db", ro)
		if err != nil {
			t.Fatalf("open workspace readonly=%t: %v", ro, err)
		}
		if s.store.generations["main"] != 0 || s.store.policy.ReadOnly != ro {
			t.Error("wrong starting state")
		}
		if err := s.close(t.Context()); err != nil {
			t.Fatalf("close: %v", err)
		}
	}
	if h.loads != 0 {
		t.Errorf("metadata triggered %d graph loads", h.loads)
	}
}
func TestDamagedWorkspace(t *testing.T) {
	for _, fault := range []string{"removed", "empty", "changed"} {
		h := fixtureHost(t)
		ctx := t.Context()
		in := Invocation{Broker: h, Budget: h}
		s, err := openWorkspace(ctx, in, "/db/one.db", false)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		path := s.store.leases["main"].Path
		if fault == "changed" {
			if _, err := s.store.c.ExecContext(ctx, "ALTER TABLE main.howl_objects ADD COLUMN extra TEXT"); err != nil {
				t.Fatalf("alter: %v", err)
			}
		}
		if err := s.close(t.Context()); err != nil {
			t.Fatalf("close: %v", err)
		}
		switch fault {
		case "removed":
			err = os.Remove(path)
		case "empty":
			err = os.Truncate(path, 0)
		}
		if err != nil {
			t.Fatalf("damage: %v", err)
		}
		if s, err := openWorkspace(ctx, in, "/db/one.db", false); err == nil {
			s.close(t.Context())
			t.Errorf("accepted %s workspace", fault)
		}
	}
}

// A file that is no database is damage whether it is opened or attached.
func TestDamagedImageIsDamageWhenAttached(t *testing.T) {
	h := routeHost(t)
	path := filepath.Join(h.dir, h.roots[peerPath]+" space.db")
	testutil.FailErr(t, "damage", os.WriteFile(path, bytes.Repeat([]byte("damaged "), 1024), 0600))
	for name, args := range map[string][]string{
		"opened":   {peerPath, "SELECT * FROM facts"},
		"attached": {mainPath, "ATTACH '" + peerPath + "' AS peer; SELECT * FROM peer.facts"},
	} {
		if _, err := Run(t.Context(), Invocation{Args: args, Broker: h, Budget: h, OperationID: name}); Kind(err) != Recovery {
			t.Errorf("%s: %s (%v)", name, Kind(err), errors.Unwrap(err))
		}
	}
}

type forceReadOnly struct{ *testHost }

func (h forceReadOnly) Open(ctx context.Context, op string, requested bool) (*Lease, error) {
	l, err := h.testHost.Open(ctx, op, true)
	if err == nil && l.New {
		l.Memory = true
		l.Path = ""
		l.Initialized = nil
	}
	return l, err
}
func TestReadOnlyAuthority(t *testing.T) {
	for _, durable := range []bool{false, true} {
		h := graphHost(t)
		var before []byte
		path := filepath.Join(h.dir, "rootA space.db")
		if durable {
			invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE saved AS SELECT 7 AS n;")
			var err error
			before, err = os.ReadFile(path)
			testutil.FailErr(t, "read file", err)
		}
		for _, op := range []string{"CREATE TABLE bad(n)", "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) VALUES('s','d','a')", "CREATE TABLE peer.bad(n)", "DROP TABLE saved", "UPDATE saved SET n=3"} {
			var out bytes.Buffer
			text := "ATTACH '/db/peer.db' AS peer; CREATE TEMP TABLE q AS SELECT a.caller FROM calls a JOIN peer.calls b ON b.caller=a.caller; SELECT caller FROM q;"
			want := "x\n"
			if durable {
				text += " SELECT n FROM saved;"
				want += "7\n"
			}
			r, err := Run(t.Context(), Invocation{Broker: forceReadOnly{h}, Budget: h, OperationID: "force", Args: []string{mainPath}, Stdin: strings.NewReader(text + op), Stdout: &out, AdmitWrite: func(context.Context, Write) error { t.Fatal("write reached admission"); return nil }})
			if r.Status != 1 || err == nil || len(r.Commits) != 0 || out.String() != want {
				t.Fatalf("durable %v %s got %+v %q %v", durable, op, r, out.String(), err)
			}
		}
		files, err := os.ReadDir(h.dir)
		if err != nil || len(files) != len(h.ready) {
			t.Fatalf("unexpected files %v %v", files, err)
		}
		if durable {
			b, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(b, before) {
				t.Fatal("read-only store changed")
			}
		} else if len(files) != 0 {
			t.Fatal("created new store")
		}
	}
}

func TestRefuseRecoveryAndLostProvenance(t *testing.T) {
	for _, fault := range []string{"-journal", "-wal", "-shm", "missing proof", "orphan proof"} {
		h := graphHost(t)
		invoke(t, h, "queue", 0, "", mainPath, "CREATE TABLE q AS SELECT 1 AS x")
		path := filepath.Join(h.dir, "rootA space.db")
		if fault[0] == '-' {
			if err := os.WriteFile(path+fault, []byte("owned"), 0600); err != nil {
				testutil.FailErr(t, "write file", err)
			}
		} else {
			s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h}, mainPath, false)
			testutil.FailErr(t, "open workspace", err)
			q := "DELETE FROM main.howl_objects"
			if fault == "orphan proof" {
				q = "DROP TABLE main.q"
			}
			if _, err := s.store.c.ExecContext(t.Context(), q); err != nil {
				testutil.FailErr(t, "exec context", err)
			}
			if err := s.close(t.Context()); err != nil {
				testutil.FailErr(t, "close", err)
			}
		}
		invoke(t, h, "probe", 1, "", "-readonly", mainPath, "SELECT 1")
		if fault[0] == '-' {
			b, err := os.ReadFile(path + fault)
			if err != nil || string(b) != "owned" {
				t.Fatalf("recovered %s: %v", fault, err)
			}
		}
	}
}

func TestPinnedGenerations(t *testing.T) {
	for _, q := range []string{"SELECT * FROM q", "DELETE FROM q"} {
		h := graphHost(t)
		invoke(t, h, "queue", 0, "", mainPath, "CREATE TABLE q AS SELECT 1 AS x")
		var out bytes.Buffer
		s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h, OperationID: "stale", Stdout: &out, Stderr: &out, AdmitWrite: func(context.Context, Write) error { return nil }}, mainPath, false)
		testutil.FailErr(t, "open workspace", err)
		invoke(t, h, "advance", 0, "", mainPath, "UPDATE q SET x=2")
		if err := s.script(t.Context(), strings.NewReader(q)); err == nil || out.Len() != 0 || len(s.result.Commits) != 0 {
			t.Errorf("stale %q, output %q, err %v", q, out.String(), err)
		}
		if err := s.close(t.Context()); err != nil {
			testutil.FailErr(t, "close", err)
		}
		invoke(t, h, "validate", 0, "2\n", mainPath, "SELECT x FROM q")
	}
}
