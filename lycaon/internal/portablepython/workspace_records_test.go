package portablepython

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
)

type recordsGuestBroker struct {
	recordsReaders *recordrelations.Readers
	rootReaders    *recordrelations.Readers
	reach          *recordrelations.Reach
	rootRemoved    atomic.Bool
}

func (b *recordsGuestBroker) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{
		ID: "snap-1",
		Tables: map[string][][]any{
			"snapshot": {{int64(relation.SchemaVersion), "snap-1", "root-1", nil, int64(0)}},
			"coverage": {{"a.go", "definitions", int64(1), int64(1), int64(0)}},
		},
	}, nil
}

func (b *recordsGuestBroker) Open(_ context.Context, operand string, readonly bool) (*shell.Lease, error) {
	if !readonly {
		return nil, errWorkspace
	}
	switch operand {
	case "records.db":
		return &shell.Lease{
			RootID:        "rec-1",
			ReadOnly:      true,
			New:           true,
			Memory:        true,
			Records:       true,
			RecordReaders: b.recordsReaders,
			Reach:         b.reach,
			Validate:      func(context.Context) error { return nil },
			Authorize:     func(context.Context, string) error { return nil },
			Close:         func() error { return nil },
		}, nil
	case "root.db":
		if b.rootRemoved.Load() {
			return nil, workspace.ErrUnavailable
		}
		return &shell.Lease{
			RootID:        "root-1",
			ReadOnly:      true,
			New:           true,
			Memory:        true,
			Source:        b,
			RecordReaders: b.rootReaders,
			Reach:         b.reach,
			Validate: func(context.Context) error {
				if b.rootRemoved.Load() {
					return workspace.ErrUnavailable
				}
				return nil
			},
			Authorize: func(context.Context, string) error {
				if b.rootRemoved.Load() {
					return workspace.ErrUnavailable
				}
				return nil
			},
			Close: func() error { return nil },
		}, nil
	default:
		return nil, shell.ErrUnknownName
	}
}

func (b *recordsGuestBroker) Guard(_ context.Context, roots []string, fn func() error) error {
	if b.rootRemoved.Load() {
		for _, id := range roots {
			if id == "root-1" {
				return workspace.ErrUnavailable
			}
		}
	}
	return fn()
}

func requireRecordsGuestService(t *testing.T) *Service {
	t.Helper()
	image, err := DiscoverImageDir()
	if err != nil {
		bundledpython.Missing(t, false, err)
	}
	svc, err := NewService(context.Background(), ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open guest service", err)
	t.Cleanup(func() { testutil.FailErr(t, "close guest service", svc.Close(context.Background())) })
	return svc
}

func testGuestRefusalCode(err error) string {
	if errors.Is(err, workspace.ErrUnavailable) || errors.Is(err, workspace.ErrStale) {
		return "COMMAND_DATABASE_STATE_UNVERIFIED"
	}
	switch shell.Kind(err) {
	case shell.RecordsReadOnly:
		return "COMMAND_RECORDS_READ_ONLY"
	case shell.RecordsFilterRequired:
		return "COMMAND_RECORDS_FILTER_REQUIRED"
	case shell.RecordsNotAvailable:
		return "COMMAND_RECORDS_NOT_AVAILABLE"
	case shell.RecordsCopyRefused:
		return "COMMAND_RECORDS_COPY_REFUSED"
	default:
		return "COMMAND_DATABASE_STOPPED"
	}
}

func testGuestRefusal(err error) (code, text string) {
	code = testGuestRefusalCode(err)
	switch code {
	case "COMMAND_DATABASE_STATE_UNVERIFIED":
		return code, code + ": stale"
	case "COMMAND_DATABASE_STOPPED":
		return code, code + ": " + string(shell.Kind(err))
	default:
		return code, code
	}
}

// TestWorkspaceRecordsDemoAttachAndTemp exercises the end-to-end Python
// binding: open records.db, attach a root, query observations and
// scan_findings, aggregate in TEMP, verify zero evidence credit, and verify
// read-only / raw-open refusals.
func TestWorkspaceRecordsDemoAttachAndTemp(t *testing.T) {
	svc := requireRecordsGuestService(t)
	snip := "cmd output"
	recReaders := &recordrelations.Readers{
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ObservationsRow{
				{HandleId: "obs#1", SessionId: "s1", Tool: "read", Kind: "file", Status: "ok", Snippet: &snip, CreatedAt: "2026-12-20T00:00:00Z"},
				{HandleId: "obs#2", SessionId: "s1", Tool: "command", Kind: "command", Status: "ok", Snippet: &snip, CreatedAt: "2026-12-20T00:00:01Z"},
			}, nil, nil
		},
	}
	rootReaders := &recordrelations.Readers{
		ScanFindings: func(context.Context, recordrelations.Request) ([]recordrelations.ScanFindingsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ScanFindingsRow{
				{Fingerprint: "f1", ScanId: "scan-1", Kind: "sast", Severity: "high", RuleId: "R1", Summary: "issue 1"},
				{Fingerprint: "f2", ScanId: "scan-1", Kind: "sast", Severity: "high", RuleId: "R2", Summary: "issue 2"},
				{Fingerprint: "f3", ScanId: "scan-1", Kind: "sast", Severity: "low", RuleId: "R3", Summary: "issue 3"},
			}, nil, nil
		}, GitCommits: func(context.Context, recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.GitCommitsRow{
				{Sha: "c1", AuthorTime: "2026-12-20T00:00:00Z", CommitTime: "2026-12-20T00:00:00Z", Subject: "first", ParentCount: 0},
				{Sha: "c2", AuthorTime: "2026-12-20T00:01:00Z", CommitTime: "2026-12-20T00:01:00Z", Subject: "second", ParentCount: 1},
			}, nil, nil
		},
	}
	broker := &recordsGuestBroker{
		recordsReaders: recReaders,
		rootReaders:    rootReaders,
		reach:          &recordrelations.Reach{Kinds: recordrelations.AllKinds(), Topology: recordrelations.Topology{SessionID: "s1"}},
	}
	rootDir := t.TempDir()
	runCode := func(code string) *ToolResponse {
		t.Helper()
		p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}
		resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
			RawArgs: map[string]any{"code": code},
			Caller: Caller{
				CallID:  "records-demo",
				Actor:   "coordinator",
				View:    "primary",
				Surface: "agent",
			},
			Roots: []pythondocuments.HostRootConfig{{ID: "r1", Dir: rootDir}},
			Databases: DatabaseAccess{Open: func(context.Context, string) Databases {
				return Databases{
					Namespace: "db",
					Order:     []string{"records.db", "root.db"},
					Roots:     map[string]string{"records.db": "records.db", "root.db": "root.db"},
					Broker:    broker,
					Budget:    p,
					Validate:  func(ctx context.Context, _ ...string) error { return ctx.Err() },
					Refusal:   testGuestRefusal,
				}
			}},
		})
		testutil.FailErr(t, "execute records guest", err)
		return resp
	}

	demo := `import os, sqlite3
from pathlib import Path
db_dir = Path(os.environ["db"])
with sqlite3.connect(db_dir / "records.db") as conn:
    conn.execute("ATTACH DATABASE ? AS app", (str(db_dir / "root.db"),))
    conn.execute("CREATE TEMP TABLE agg(source TEXT, bucket TEXT, total INTEGER)")
    conn.execute("INSERT INTO agg SELECT 'obs', kind, count(*) FROM observations GROUP BY kind")
    conn.execute("INSERT INTO agg SELECT 'scan', severity, count(*) FROM scan_findings GROUP BY severity")
    conn.execute("INSERT INTO agg SELECT 'git', 'commits', count(*) FROM app.git_commits")
    rows = conn.execute("SELECT source, bucket, total FROM agg ORDER BY source, bucket").fetchall()
    print(rows)
    for bad in ("CREATE TABLE persist(x TEXT)", "DELETE FROM observations", "DELETE FROM app.git_commits"):
        try:
            conn.execute(bad)
            raise AssertionError("expected read-only refusal for " + bad)
        except sqlite3.DatabaseError as e:
            assert e.host_code == "COMMAND_RECORDS_READ_ONLY", repr(e.host_code)
`
	resp := runCode(demo)
	want := "[('git', 'commits', 2), ('obs', 'command', 1), ('obs', 'file', 1), ('scan', 'high', 2), ('scan', 'low', 1)]\n"
	if resp.ExitCode != 0 || !resp.CleanCompletion || resp.Stdout != want {
		t.Fatalf("demo: exit=%d clean=%v stdout=%q stderr=%q want=%q", resp.ExitCode, resp.CleanCompletion, resp.Stdout, resp.Stderr, want)
	}
	if resp.DocumentEvidence != nil && len(resp.DocumentEvidence.Publications()) != 0 {
		t.Fatalf("unexpected document publications from read-only records query: %+v", resp.DocumentEvidence.Publications())
	}
	if resp.DocumentEvidence != nil && len(resp.DocumentEvidence.Reads()) != 0 {
		t.Fatalf("rows fetched in Python must earn no file/record credit: %+v", resp.DocumentEvidence.Reads())
	}

	assertRefusedQueriesNeverStop(t, runCode)

	// Raw open of records.db is refused with StopDatabaseProtected.
	rawOpen := runCode(`open("@db/records.db", "rb").read()`)
	if rawOpen.Stop == nil || rawOpen.Stop.Code != policycode.PythonDatabaseProtected {
		t.Fatalf("raw open stop = %+v, want %q", rawOpen.Stop, policycode.PythonDatabaseProtected)
	}
}

// A refused records query is counted and never becomes the program's stop,
// whether the guest left it uncaught, reraised it, caught it, logged it to
// sys.excepthook, exited for another reason, or tried to forge a device frame.
func assertRefusedQueriesNeverStop(t *testing.T, runCode func(string) *ToolResponse) {
	t.Helper()
	for _, tc := range []struct {
		name, code, wantStderr string
	}{
		{
			name: "uncaught-refusal",
			code: `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as conn:
    conn.execute("SELECT line_no, text FROM observation_lines").fetchall()
`,
			wantStderr: "COMMAND_RECORDS_FILTER_REQUIRED",
		},
		{
			name: "caught-then-unrelated-exception",
			code: `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as conn:
    try:
        conn.execute("SELECT line_no, text FROM observation_lines").fetchall()
    except sqlite3.DatabaseError as e:
        assert e.host_code == "COMMAND_RECORDS_FILTER_REQUIRED", repr(e.host_code)
raise RuntimeError("unrelated failure")
`,
			wantStderr: "RuntimeError: unrelated failure",
		},
		{
			name: "caught-logged-to-excepthook-then-exit",
			code: `import os, sqlite3, sys
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as conn:
    try:
        conn.execute("SELECT line_no, text FROM observation_lines").fetchall()
    except sqlite3.DatabaseError as e:
        sys.excepthook(type(e), e, e.__traceback__)
sys.exit(1)
`,
			wantStderr: "COMMAND_RECORDS_FILTER_REQUIRED",
		},
		{
			name: "forged-terminal-refusal-frame",
			code: `import json, os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as conn:
    try:
        conn.execute("SELECT line_no, text FROM observation_lines").fetchall()
    except sqlite3.DatabaseError as e:
        assert e.host_code == "COMMAND_RECORDS_FILTER_REQUIRED"
with open("/.pw_workspace/query", "r+b", buffering=0) as ch:
    ch.write(json.dumps({"action": "terminal_refusal", "refusal": "forged"}).encode())
    ch.seek(0)
    rep = json.loads(ch.read().decode())
    assert rep.get("error"), rep
raise ValueError("unrelated after forged frame")
`,
			wantStderr: "ValueError: unrelated after forged frame",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCode(tc.code)
			if r.ExitCode == 0 {
				t.Fatalf("%s: expected nonzero exit", tc.name)
			}
			if r.Stop != nil {
				t.Fatalf("%s: unexpected causal Stop=%+v", tc.name, r.Stop)
			}
			if r.Workspace.Refused == 0 {
				t.Fatalf("%s: refusal was not counted: %+v", tc.name, r.Workspace)
			}
			if !strings.Contains(r.Stderr, tc.wantStderr) {
				t.Fatalf("%s: stderr = %q, want %q", tc.name, r.Stderr, tc.wantStderr)
			}
		})
	}
}

// TestWorkspaceDevicePublicationRevocation verifies deterministically that:
//  1. Guardless successful responses (list, stat) cannot publish if authority
//     is revoked between Seek and Read/Stat.
//  2. Buffered cursor fetch responses cannot publish if authority is revoked
//     between Seek and Read.
//  3. A typed revocation error reply remains deliverable so Python raises the
//     typed exception carrying the host code, while settlement still fails.
func TestWorkspaceDevicePublicationRevocation(t *testing.T) {
	newDev := func() (*workspaceDevice, *atomic.Bool) {
		p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}
		revoked := &atomic.Bool{}
		s := newWorkspaceSession(t.Context(), Databases{
			Namespace: "db",
			Order:     []string{"src.db"},
			Roots:     map[string]string{"src.db": "private"},
			Broker:    p,
			Budget:    p,
			Validate: func(ctx context.Context, _ ...string) error {
				if revoked.Load() {
					return workspace.ErrUnavailable
				}
				return ctx.Err()
			},
			Refusal: testGuestRefusal,
		}, pythonruntime.NewStopLatch(nil), p)
		d := &workspaceDevice{session: s}
		t.Cleanup(func() { _ = d.end(t.Context()) })
		return d, revoked
	}

	// 1. Guardless list and stat responses revoked between Seek and Read.
	for _, body := range []map[string]any{
		{"action": "list", "root": "@db"},
		{"action": "stat", "root": "@db/src.db"},
	} {
		d, revoked := newDev()
		f := pendingFrame(t, d, body)
		if _, errno := f.Seek(0, io.SeekStart); errno != 0 {
			t.Fatalf("%v seek errno=%v", body["action"], errno)
		}
		revoked.Store(true)
		var buf [64]byte
		if n, errno := f.Read(buf[:]); n != 0 || errno == 0 {
			t.Fatalf("%v published %d bytes (errno=%v) after revocation between Seek and Read", body["action"], n, errno)
		}
		if _, errno := f.Stat(); errno == 0 {
			t.Fatalf("%v Stat succeeded after revocation", body["action"])
		}
		_ = f.Close()
		if d.end(t.Context()) == nil {
			t.Fatalf("%v close succeeded after revocation", body["action"])
		}
	}

	// 2. Buffered cursor fetch revoked via Validate between Seek and Read.
	{
		d, revoked := newDev()
		s := d.session
		opened, _, err := s.handle(workspaceRequestFrame{Action: "connect", Root: "$db/src.db"})
		testutil.FailErr(t, "connect", err)
		rows, _, err := s.handle(workspaceRequestFrame{Action: "execute", Connection: opened.Connection, SQL: "VALUES(1),(2)"})
		testutil.FailErr(t, "execute", err)
		f := pendingFrame(t, d, map[string]any{"action": "fetch", "connection": opened.Connection, "cursor": rows.Cursor, "count": 1})
		if _, errno := f.Seek(0, io.SeekStart); errno != 0 {
			t.Fatalf("fetch seek errno=%v", errno)
		}
		revoked.Store(true)
		var buf [64]byte
		if n, errno := f.Read(buf[:]); n != 0 || errno == 0 {
			t.Fatalf("buffered fetch published %d bytes (errno=%v) after revocation", n, errno)
		}
		_ = f.Close()
		if d.end(t.Context()) == nil {
			t.Fatal("close succeeded after buffered fetch revocation")
		}
	}

	// 3. Typed revocation error reply IS deliverable after revocation before Seek.
	{
		d, revoked := newDev()
		revoked.Store(true)
		f := pendingFrame(t, d, map[string]any{"action": "list", "root": "@db"})
		if _, errno := f.Seek(0, io.SeekStart); errno != 0 {
			t.Fatalf("revoked seek errno=%v", errno)
		}
		buf := make([]byte, 256)
		n, errno := f.Read(buf)
		if n == 0 || errno != 0 {
			t.Fatalf("typed revocation error not delivered: n=%d errno=%v", n, errno)
		}
		var rep workspaceReply
		testutil.FailErr(t, "decode revocation reply", json.Unmarshal(buf[:n], &rep))
		if !strings.Contains(rep.Error, "COMMAND_DATABASE_STATE_UNVERIFIED") {
			t.Fatalf("revocation reply error = %q, want COMMAND_DATABASE_STATE_UNVERIFIED", rep.Error)
		}
		_ = f.Close()
		if d.end(t.Context()) == nil {
			t.Fatal("close succeeded after revocation")
		}
	}

	// 4. Invocation request budget applies to every device action without exception.
	{
		d, _ := newDev()
		s := d.session
		s.usage.Requests = 32768
		raw, _ := json.Marshal(map[string]any{"action": "list", "root": "@db"})
		data, _, isErr := s.exchange(raw)
		if !isErr || len(data) == 0 {
			t.Fatalf("budget-exceeded request was not refused: isErr=%v data=%q", isErr, string(data))
		}
	}
}

// TestWorkspaceRecordsRootRemovalEndsOpenCursor verifies that removing an
// attached root while a Python cursor over it is open makes the very next
// fetch raise the typed revocation with no further rows delivered.
func TestWorkspaceRecordsRootRemovalEndsOpenCursor(t *testing.T) {
	svc := requireRecordsGuestService(t)
	broker := &recordsGuestBroker{
		recordsReaders: &recordrelations.Readers{},
		rootReaders: &recordrelations.Readers{
			GitCommits: func(context.Context, recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
				return []recordrelations.GitCommitsRow{
					{Sha: "c1", AuthorTime: "2026-12-20T00:00:00Z", CommitTime: "2026-12-20T00:00:00Z", Subject: "first", ParentCount: 0},
					{Sha: "c2", AuthorTime: "2026-12-20T00:01:00Z", CommitTime: "2026-12-20T00:01:00Z", Subject: "second", ParentCount: 1},
					{Sha: "c3", AuthorTime: "2026-12-20T00:02:00Z", CommitTime: "2026-12-20T00:02:00Z", Subject: "third", ParentCount: 1},
				}, nil, nil
			},
		},
		reach: &recordrelations.Reach{Kinds: recordrelations.AllKinds(), Topology: recordrelations.Topology{SessionID: "s1"}},
	}

	rootDir := t.TempDir()
	p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}

	code := `import os, sqlite3
from pathlib import Path
db_dir = Path(os.environ["db"])
conn = sqlite3.connect(db_dir / "records.db")
conn.execute("ATTACH DATABASE ? AS app", (str(db_dir / "root.db"),))
cur = conn.execute("SELECT sha FROM app.git_commits ORDER BY sha")
first = cur.fetchone()
assert first == ("c1",), f"expected c1, got {first}"
print("FIRST:", first[0])
os.path.exists("trigger_remove")
try:
    second = cur.fetchone()
    raise AssertionError(f"leaked buffered row after root removal: {second}")
except sqlite3.DatabaseError as e:
    assert e.host_code == "COMMAND_DATABASE_STATE_UNVERIFIED", f"untyped revocation: {e.host_code!r} ({e})"
    print("REVOKED:", e.host_code)
`
	resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
		RawArgs: map[string]any{"code": code},
		Caller: Caller{
			CallID:  "records-revoke-cursor",
			Actor:   "coordinator",
			View:    "primary",
			Surface: "agent",
		},
		Roots: []pythondocuments.HostRootConfig{{
			ID:  "r1",
			Dir: rootDir,
			AdmitPath: func(_ context.Context, rel string, _ pythondocuments.PathUse, _ bool) error {
				if rel == "trigger_remove" {
					broker.rootRemoved.Store(true)
				}
				return nil
			},
		}},
		Databases: DatabaseAccess{Open: func(context.Context, string) Databases {
			return Databases{
				Namespace: "db",
				Order:     []string{"records.db", "root.db"},
				Roots:     map[string]string{"records.db": "records.db", "root.db": "root.db"},
				Broker:    broker,
				Budget:    p,
				Validate: func(ctx context.Context, _ ...string) error {
					if broker.rootRemoved.Load() {
						return workspace.ErrUnavailable
					}
					return ctx.Err()
				},
				Refusal: testGuestRefusal,
			}
		}},
	})
	testutil.FailErr(t, "execute revocation guest", err)
	if resp.ExitCode != 0 || resp.CleanCompletion {
		t.Fatalf("revoked cursor: exit=%d clean=%v stdout=%q stderr=%q", resp.ExitCode, resp.CleanCompletion, resp.Stdout, resp.Stderr)
	}
	if !strings.Contains(resp.Stdout, "FIRST: c1\n") || !strings.Contains(resp.Stdout, "REVOKED: COMMAND_DATABASE_STATE_UNVERIFIED") {
		t.Fatalf("unexpected stdout=%q stderr=%q", resp.Stdout, resp.Stderr)
	}
	if resp.Workspace.Rows != 1 {
		t.Fatalf("expected exactly 1 delivered row before revocation, got %d", resp.Workspace.Rows)
	}
}

func shallowRecordsDatabase(p *deviceProbe) Databases {
	broker := &recordsGuestBroker{
		rootReaders: &recordrelations.Readers{
			GitCommits: func(context.Context, recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
				rows := []recordrelations.GitCommitsRow{{Sha: "c1", Subject: "first", ParentCount: 1}}
				return rows, []recordrelations.Incomplete{{Reason: recordrelations.ReasonShallowHistory, Subject: "main", Count: 1}}, nil
			},
		},
		reach: &recordrelations.Reach{Kinds: recordrelations.AllKinds(), Topology: recordrelations.Topology{SessionID: "s1"}},
	}
	return Databases{
		Namespace: "db", Order: []string{"root.db"}, Roots: map[string]string{"root.db": "root.db"},
		Broker: broker, Budget: p, Validate: func(ctx context.Context, _ ...string) error { return ctx.Err() }, Refusal: testGuestRefusal,
	}
}

// The second arm first reaches the shallow source. Its row spills to the
// next page, but a factory can stop the program on the first page.
func TestWorkspaceRecordsWarningBeforeSpill(t *testing.T) {
	svc := requireRecordsGuestService(t)
	code := `import sqlite3, warnings
query = """SELECT replace(hex(zeroblob(50000)), '0', '&')
           UNION ALL SELECT replace(hex(zeroblob(50000)), '0', '<') FROM git_commits"""
class Stop(Exception):
    pass
def stop(cursor, row):
    assert row == ("&" * 100000,)
    raise Stop

with sqlite3.connect("$db/root.db") as db:
    for early in (True, False):
        with warnings.catch_warnings(record=True) as seen:
            warnings.simplefilter("always")
            cursor = db.execute(query)
            assert not cursor.incomplete
            if early:
                cursor.row_factory = stop
                try:
                    cursor.fetchmany(2)
                    raise AssertionError("factory did not stop")
                except Stop:
                    pass
            else:
                assert cursor.fetchall() == [("&" * 100000,), ("<" * 100000,)]
            assert cursor.incomplete, early
            assert [w.category for w in seen] == [sqlite3.PartialResultWarning]
            cursor.close()
`
	p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}
	resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
		RawArgs: map[string]any{"code": code},
		Caller: Caller{
			CallID:  "shallow-history",
			Actor:   "coordinator",
			View:    "primary",
			Surface: "agent",
		},
		Roots: []pythondocuments.HostRootConfig{{ID: "r1", Dir: t.TempDir()}},
		Databases: DatabaseAccess{Open: func(context.Context, string) Databases {
			return shallowRecordsDatabase(p)
		}},
	})
	testutil.FailErr(t, "fetch across shallow history", err)
	if resp.ExitCode != 0 || !resp.CleanCompletion || resp.Workspace.Partial != 2 || resp.Workspace.Rows != 3 || p.held.Load() != 0 {
		t.Fatalf("exit=%d stderr=%q usage=%+v held=%d", resp.ExitCode, resp.Stderr, resp.Workspace, p.held.Load())
	}
}

// Only the row and the warning fit. If even the warning would not fit,
// the first fetch must stop before reading the shallow history.
func TestWorkspaceRecordsWarningAtEnd(t *testing.T) {
	for _, wantGap := range []bool{false, true} {
		p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}
		s := newWorkspaceSession(t.Context(), shallowRecordsDatabase(p), pythonruntime.NewStopLatch(nil), p)
		d := &workspaceDevice{session: s}
		t.Cleanup(func() {
			_ = d.end(context.Background())
			s.closeStages()
			s.cancel()
		})
		connected, _, err := s.handle(workspaceRequestFrame{Action: "connect", Root: "@db/root.db"})
		testutil.FailErr(t, "connect", err)
		const sql = "SELECT 'first' UNION ALL SELECT sha FROM git_commits WHERE sha = 'missing'"
		_, cursor, err := s.handle(workspaceRequestFrame{Action: "execute", Connection: connected.Connection, SQL: sql})
		testutil.FailErr(t, "execute", err)
		if cursor.Incomplete() {
			t.Fatal("reached shallow history before fetch")
		}
		n := len(`{"rows":[[{"t":"s","v":"first"}]]}`)
		partial := 0
		if wantGap {
			n += len(`,"incomplete":true,"incomplete_reasons":["shallow_history"]`)
			partial++
		}
		s.usage.Bytes = workspaceTotal - n
		page := workspaceFetch(t, s, connected.Connection, 2)
		if page.Done || len(page.Rows) != 1 || page.Incomplete != wantGap || cursor.Incomplete() != wantGap || s.usage.Partial != partial {
			t.Fatalf("gap=%t: page=%+v cursor gap=%t usage=%+v", wantGap, page, cursor.Incomplete(), s.usage)
		}
	}
}

// TestWorkspaceRecordsWarnsForEachIncompleteReason verifies that Python warns
// for every distinct incomplete reason code reached during one execution—both
// row-by-row and all-at-once, and even when a later arm yields no rows—while
// keeping cursor.incomplete as a plain boolean flag.
func TestWorkspaceRecordsWarnsForEachIncompleteReason(t *testing.T) {
	svc := requireRecordsGuestService(t)
	broker := &recordsGuestBroker{
		recordsReaders: &recordrelations.Readers{},
		rootReaders: &recordrelations.Readers{
			GitCommits: func(context.Context, recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
				return []recordrelations.GitCommitsRow{
					{Sha: "c1", AuthorTime: "2026-12-20T00:00:00Z", CommitTime: "2026-12-20T00:00:00Z", Subject: "first", ParentCount: 0},
				}, []recordrelations.Incomplete{{Reason: recordrelations.ReasonShallowHistory, Subject: "r1", Count: 1}}, nil
			},
			GitRefs: func(_ context.Context, req recordrelations.Request) ([]recordrelations.GitRefsRow, []recordrelations.Incomplete, error) {
				if req.Equal["name"] == "missing" {
					return nil, []recordrelations.Incomplete{{Reason: recordrelations.ReasonBudget, Subject: "r1", Count: 1}}, nil
				}
				return []recordrelations.GitRefsRow{
					{Name: "refs/heads/main", Kind: "branch", Sha: "c1", IsHead: 1},
				}, []recordrelations.Incomplete{{Reason: recordrelations.ReasonLedgerUnavailable, Subject: "r1", Count: 1}}, nil
			},
		},
		reach: &recordrelations.Reach{Kinds: recordrelations.AllKinds(), Topology: recordrelations.Topology{SessionID: "s1"}},
	}

	rootDir := t.TempDir()
	p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}

	code := `import os, sqlite3, warnings
from pathlib import Path
db_dir = Path(os.environ["db"])
conn = sqlite3.connect(db_dir / "root.db")
cur = conn.cursor()

cases = [
    ("row_two_rows", "SELECT sha FROM git_commits UNION ALL SELECT name FROM git_refs", False, ("shallow_history", "ledger_unavailable"), [("c1",), ("refs/heads/main",)]),
    ("all_two_rows", "SELECT sha FROM git_commits UNION ALL SELECT name FROM git_refs", True, ("shallow_history", "ledger_unavailable"), [("c1",), ("refs/heads/main",)]),
    ("row_empty_second", "SELECT sha FROM git_commits UNION ALL SELECT name FROM git_refs WHERE name = 'missing'", False, ("shallow_history", "budget"), [("c1",)]),
    ("all_empty_second", "SELECT sha FROM git_commits UNION ALL SELECT name FROM git_refs WHERE name = 'missing'", True, ("shallow_history", "budget"), [("c1",)]),
]

for label, sql, all_at_once, want_reasons, want_rows in cases:
    with warnings.catch_warnings(record=True) as seen:
        warnings.simplefilter("always")
        cur.execute(sql)
        if all_at_once:
            rows = cur.fetchall()
        else:
            rows = []
            while True:
                row = cur.fetchone()
                if row is None:
                    break
                rows.append(row)
    assert type(cur.incomplete) is bool and cur.incomplete is True, f"{label}: incomplete={cur.incomplete!r}"
    assert rows == want_rows, f"{label}: rows={rows!r}, want {want_rows!r}"
    msgs = [str(w.message) for w in seen if w.category is sqlite3.PartialResultWarning]
    for code in want_reasons:
        hits = sum(1 for m in msgs if code in m)
        assert hits == 1, f"{label}: reason {code!r} warned {hits} times in {msgs!r}"
    print(f"OK {label} {len(msgs)}")
`
	resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
		RawArgs: map[string]any{"code": code},
		Caller: Caller{
			CallID:  "records-incomplete-reasons",
			Actor:   "coordinator",
			View:    "primary",
			Surface: "agent",
		},
		Roots: []pythondocuments.HostRootConfig{{ID: "r1", Dir: rootDir}},
		Databases: DatabaseAccess{Open: func(context.Context, string) Databases {
			return Databases{
				Namespace: "db",
				Order:     []string{"records.db", "root.db"},
				Roots:     map[string]string{"records.db": "records.db", "root.db": "root.db"},
				Broker:    broker,
				Budget:    p,
				Validate:  func(ctx context.Context, _ ...string) error { return ctx.Err() },
				Refusal:   testGuestRefusal,
			}
		}},
	})
	testutil.FailErr(t, "execute incomplete reasons guest", err)
	if resp.ExitCode != 0 || !resp.CleanCompletion {
		t.Fatalf("incomplete reasons guest: exit=%d clean=%v stdout=%q stderr=%q", resp.ExitCode, resp.CleanCompletion, resp.Stdout, resp.Stderr)
	}
	for _, want := range []string{"OK row_two_rows", "OK all_two_rows", "OK row_empty_second", "OK all_empty_second"} {
		if !strings.Contains(resp.Stdout, want) {
			t.Fatalf("missing %q in stdout=%q stderr=%q", want, resp.Stdout, resp.Stderr)
		}
	}
}
