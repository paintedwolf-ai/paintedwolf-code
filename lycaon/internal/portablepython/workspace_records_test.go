package portablepython

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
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
			"snapshot": {{int64(1), "snap-1", "root-1"}},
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
		if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" {
			t.Fatalf("required guest image unavailable: %v", err)
		}
		t.Skip("staged portable Python image unavailable")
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

func testGuestRefusalToken(err error) string {
	if errors.Is(err, workspace.ErrUnavailable) || errors.Is(err, workspace.ErrStale) {
		return "COMMAND_DATABASE_STATE_UNVERIFIED: database_stale"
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
		return "COMMAND_DATABASE_STOPPED: " + string(shell.Kind(err))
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
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, error) {
			return []recordrelations.ObservationsRow{
				{HandleId: "obs#1", SessionId: "s1", Tool: "read", Kind: "file", Status: "ok", Snippet: &snip, CreatedAt: "2026-12-20T00:00:00Z"},
				{HandleId: "obs#2", SessionId: "s1", Tool: "command", Kind: "command", Status: "ok", Snippet: &snip, CreatedAt: "2026-12-20T00:00:01Z"},
			}, nil
		},
		ScanFindings: func(context.Context, recordrelations.Request) ([]recordrelations.ScanFindingsRow, error) {
			return []recordrelations.ScanFindingsRow{
				{Fingerprint: "f1", ScanId: "scan-1", Severity: "high", RuleId: "R1", Summary: "issue 1"},
				{Fingerprint: "f2", ScanId: "scan-1", Severity: "high", RuleId: "R2", Summary: "issue 2"},
				{Fingerprint: "f3", ScanId: "scan-1", Severity: "low", RuleId: "R3", Summary: "issue 3"},
			}, nil
		},
	}
	rootReaders := &recordrelations.Readers{
		GitCommits: func(context.Context, recordrelations.Request) ([]recordrelations.GitCommitsRow, error) {
			return []recordrelations.GitCommitsRow{
				{Sha: "c1", AuthorTime: "2026-12-20T00:00:00Z", CommitTime: "2026-12-20T00:00:00Z", Subject: "first", ParentCount: 0},
				{Sha: "c2", AuthorTime: "2026-12-20T00:01:00Z", CommitTime: "2026-12-20T00:01:00Z", Subject: "second", ParentCount: 1},
			}, nil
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
			CallID:  "records-demo", Actor: "coordinator", View: "primary", Surface: "agent",
			Roots: []pythondocuments.HostRootConfig{{ID: "r1", Dir: rootDir}},
			Databases: func(context.Context, string) (Databases, error) {
				return Databases{
					Namespace: "db",
					Order:     []string{"records.db", "root.db"},
					Roots:     map[string]string{"records.db": "records.db", "root.db": "root.db"},
					Broker:    broker,
					Budget:    p,
					Validate:    func(ctx context.Context) error { return ctx.Err() },
					Refusal:     testGuestRefusalToken,
					RefusalCode: testGuestRefusalCode,
				}, nil
			},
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
	if resp.EvidenceSummary != nil && len(resp.EvidenceSummary.ReadGroups) != 0 {
		t.Fatalf("rows fetched in Python must earn no file/record credit: %+v", resp.EvidenceSummary)
	}

	// (a) Normal uncaught refusal, (c) replaced sys.excepthook, and (d) reraised
	// refusal all propagate through the host bootstrap exception boundary.
	for _, tc := range []struct {
		name, code string
	}{
		{
			name: "uncaught-normal",
			code: `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as conn:
    conn.execute("SELECT line_no, text FROM observation_lines").fetchall()
`,
		},
		{
			name: "replaced-excepthook",
			code: `import os, sqlite3, sys
from pathlib import Path
sys.excepthook = lambda *a: None
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as conn:
    conn.execute("SELECT line_no, text FROM observation_lines").fetchall()
`,
		},
		{
			name: "reraised-refusal",
			code: `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as conn:
    try:
        conn.execute("SELECT line_no, text FROM observation_lines").fetchall()
    except sqlite3.DatabaseError as e:
        assert e.host_code == "COMMAND_RECORDS_FILTER_REQUIRED", repr(e.host_code)
        raise
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCode(tc.code)
			if r.ExitCode == 0 || r.RecordsRefusal == nil || shell.Kind(r.RecordsRefusal) != shell.RecordsFilterRequired {
				t.Fatalf("%s: exit=%d refusal=%v kind=%q stderr=%q", tc.name, r.ExitCode, r.RecordsRefusal, shell.Kind(r.RecordsRefusal), r.Stderr)
			}
		})
	}

	// (b) Caught records refusal (including when logged via sys.excepthook)
	// followed by an unrelated exception or explicit sys.exit(1) must NOT attach
	// a stale RecordsRefusal (zero false recovery).
	for _, tc := range []struct {
		name, body string
	}{
		{
			name: "caught-then-unrelated-exception",
			body: `    except sqlite3.DatabaseError as e:
        assert e.host_code == "COMMAND_RECORDS_FILTER_REQUIRED"
raise RuntimeError("unrelated failure")`,
		},
		{
			name: "caught-logged-to-excepthook-then-exit",
			body: `    except sqlite3.DatabaseError as e:
        sys.excepthook(type(e), e, e.__traceback__)
sys.exit(1)`,
		},
		{
			name: "caught-logged-to-excepthook-then-unrelated-exception",
			body: `    except sqlite3.DatabaseError as e:
        sys.excepthook(type(e), e, e.__traceback__)
raise ValueError("later unrelated failure")`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCode(`import os, sqlite3, sys
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as conn:
    try:
        conn.execute("SELECT line_no, text FROM observation_lines").fetchall()
` + tc.body)
			if r.ExitCode == 0 {
				t.Fatalf("%s: expected nonzero exit", tc.name)
			}
			if r.RecordsRefusal != nil {
				t.Fatalf("%s: stale RecordsRefusal=%v attached after caught error", tc.name, r.RecordsRefusal)
			}
		})
	}

	// Raw open of records.db is refused with StopDatabaseProtected.
	rawOpen := runCode(`open("@db/records.db", "rb").read()`)
	if rawOpen.Stop == nil || rawOpen.Stop.Code != pythonruntime.StopDatabaseProtected {
		t.Fatalf("raw open stop = %+v, want %q", rawOpen.Stop, pythonruntime.StopDatabaseProtected)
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
			Validate: func(ctx context.Context) error {
				if revoked.Load() {
					return workspace.ErrUnavailable
				}
				return ctx.Err()
			},
			Refusal: testGuestRefusalToken,
		}, pythonruntime.NewStopLatch(nil), p)
		if s == nil {
			t.Fatal("newWorkspaceSession returned nil")
		}
		d := &workspaceDevice{session: s}
		t.Cleanup(func() { _ = d.close() })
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
		if d.close() == nil {
			t.Fatalf("%v close succeeded after revocation", body["action"])
		}
	}

	// 2. Buffered cursor fetch revoked via Validate between Seek and Read.
	{
		d, revoked := newDev()
		s := d.session
		if _, _, err := s.handle(workspaceRequestFrame{Action: "connect", Root: "$db/src.db"}); err != nil {
			testutil.FailErr(t, "connect", err)
		}
		if _, _, err := s.handle(workspaceRequestFrame{Action: "execute", Connection: s.connectionID, SQL: "VALUES(1),(2)"}); err != nil {
			testutil.FailErr(t, "execute", err)
		}
		f := pendingFrame(t, d, map[string]any{"action": "fetch", "connection": s.connectionID, "cursor": s.cursorID, "count": 1})
		if _, errno := f.Seek(0, io.SeekStart); errno != 0 {
			t.Fatalf("fetch seek errno=%v", errno)
		}
		revoked.Store(true)
		var buf [64]byte
		if n, errno := f.Read(buf[:]); n != 0 || errno == 0 {
			t.Fatalf("buffered fetch published %d bytes (errno=%v) after revocation", n, errno)
		}
		_ = f.Close()
		if d.close() == nil {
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
		if d.close() == nil {
			t.Fatal("close succeeded after revocation")
		}
	}

	// 4. Invocation request budget applies to ALL actions including terminal_refusal,
	// and any workspace request after terminal_refusal revokes causal attribution.
	{
		d, _ := newDev()
		s := d.session
		wantErr := &recordrelations.FilterRequiredError{Relation: recordrelations.ObservationLines, Column: "handle_id"}
		s.refusals = map[string]error{"tok-1": wantErr}
		s.usage.Requests = 32768
		raw, _ := json.Marshal(map[string]any{"action": "terminal_refusal", "refusal": "tok-1"})
		data, _, isErr := s.exchange(raw)
		if !isErr || len(data) == 0 || s.unhandledRefusal != nil {
			t.Fatalf("budget-exceeded terminal_refusal was not refused: isErr=%v unhandled=%v", isErr, s.unhandledRefusal)
		}

		// Within budget, terminal_refusal records unhandledRefusal, then a
		// subsequent request invalidates it because the process kept running.
		s.usage.Requests = 1
		_, _, isErr = s.exchange(raw)
		if isErr || s.unhandledRefusal != wantErr {
			t.Fatalf("within-budget terminal_refusal failed: isErr=%v unhandled=%v", isErr, s.unhandledRefusal)
		}
		followUp, _ := json.Marshal(map[string]any{"action": "list", "root": "@db"})
		_, _, isErr = s.exchange(followUp)
		if !isErr || s.unhandledRefusal != nil {
			t.Fatalf("subsequent request after terminal_refusal did not revoke attribution: isErr=%v unhandled=%v", isErr, s.unhandledRefusal)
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
			GitCommits: func(context.Context, recordrelations.Request) ([]recordrelations.GitCommitsRow, error) {
				return []recordrelations.GitCommitsRow{
					{Sha: "c1", AuthorTime: "2026-12-20T00:00:00Z", CommitTime: "2026-12-20T00:00:00Z", Subject: "first", ParentCount: 0},
					{Sha: "c2", AuthorTime: "2026-12-20T00:01:00Z", CommitTime: "2026-12-20T00:01:00Z", Subject: "second", ParentCount: 1},
					{Sha: "c3", AuthorTime: "2026-12-20T00:02:00Z", CommitTime: "2026-12-20T00:02:00Z", Subject: "third", ParentCount: 1},
				}, nil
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
		CallID:  "records-revoke-cursor", Actor: "coordinator", View: "primary", Surface: "agent",
		Roots: []pythondocuments.HostRootConfig{{
			ID:  "r1",
			Dir: rootDir,
			AdmitPath: func(_ context.Context, rel string, _, _ bool) error {
				if rel == "trigger_remove" {
					broker.rootRemoved.Store(true)
				}
				return nil
			},
		}},
		Databases: func(context.Context, string) (Databases, error) {
			return Databases{
				Namespace: "db",
				Order:     []string{"records.db", "root.db"},
				Roots:     map[string]string{"records.db": "records.db", "root.db": "root.db"},
				Broker:    broker,
				Budget:    p,
				Validate: func(ctx context.Context) error {
					if broker.rootRemoved.Load() {
						return workspace.ErrUnavailable
					}
					return ctx.Err()
				},
				Refusal:     testGuestRefusalToken,
				RefusalCode: testGuestRefusalCode,
			}, nil
		},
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
