package toolhost

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

type recordingSourceObserver struct {
	records []evidence.Record
}

func (o *recordingSourceObserver) CommitDeliveredSource(_ context.Context, _ string, obs evidence.DeliveredSourceObservation) (string, error) {
	rec := obs.Record()
	rec.Handle = evidence.FormatHandle(rec.Kind, len(o.records)+1)
	o.records = append(o.records, rec)
	return rec.Handle, nil
}

// TestPythonDatabaseRefusalMatchesRealSqlite3Call runs the same refused SQL
// statements through both a real `sqlite3` command call and bundled Python's
// `sqlite3` module, proving both produce the exact same rendered refusal from
// the single renderer.
func TestPythonDatabaseRefusalMatchesRealSqlite3Call(t *testing.T) {
	svc := bundledPythonService(t)
	ctx, parity := newRecordsParityFixture(t)
	f, _, frame, _ := recordsFixture(t, []string{"root"})
	ctx = sandbox.WithSessionID(curationctx.WithSession(ctx, curationctx.Session{SessionID: f.Session, Mode: "agent"}), f.Session)
	f.Runtime.Executor.Rejections.SetBlockPlane(parity.plane)
	effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "new command effects", err)
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{
			ID:             "records-parity",
			Tools:          map[string]bool{"command": true, "python": true},
			CommandEffects: effects,
		}}
	})
	t.Cleanup(func() { f.Boundary.SetProfileSource(nil) })

	renderViaPlane := func(tool string, args map[string]any) func(context.Context, *toolrejection.ToolReject) error {
		return func(callCtx context.Context, rej *toolrejection.ToolReject) error {
			return parity.plane.RejectObservation(callCtx, tool, "records-parity", args, rej)
		}
	}

	cases := []struct {
		name     string
		dbName   string
		sql      string
		wantCode policycode.Code
	}{
		{
			name:     "records-read-only",
			dbName:   recordrelations.RecordsName,
			sql:      "CREATE TABLE forbidden_py(x TEXT)",
			wantCode: policycode.CommandRecordsReadOnly,
		},
		{
			name:     "unknown-object",
			dbName:   recordrelations.RecordsName,
			sql:      "SELECT 1 FROM no_such_table_here",
			wantCode: policycode.CommandDatabaseStopped,
		},
		{
			name:     "unknown-database-name",
			dbName:   "does-not-exist.db",
			sql:      "SELECT 1",
			wantCode: policycode.CommandDatabaseNameUnknown,
		},
	}

	for _, tcCase := range cases {
		t.Run(tcCase.name, func(t *testing.T) {
			// Shell side: real sqlite3 invocation through the command tool.
			cmdArgs := map[string]any{"command": fmt.Sprintf(`sqlite3 "$db/%s" %q`, tcCase.dbName, tcCase.sql)}
			var cmdStop *toolrejection.ToolReject
			cmdRaw, cmdRunErr := f.Invoke(t, ctx, "command", cmdArgs, func(callCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
				tc.Host.Databases = frame
				tc.Effects.ReportTerminalStop = func(stop *toolrejection.ToolReject) { cmdStop = stop }
				return f.Runtime.Run(callCtx, "command", args, tc)
			})
			var cmdRendered string
			var cmdCode string
			if cmdRunErr != nil {
				if cmdStop == nil {
					cmdStop = toolrejection.AsToolReject(cmdRunErr)
				}
				if cmdStop == nil {
					t.Fatalf("real sqlite3 call failed without ToolReject: %v", cmdRunErr)
				}
				cmdCode = cmdStop.Code.String()
				cmdErr := parity.plane.RejectObservation(ctx, "command", "records-parity", cmdArgs, cmdStop.Clone())
				cmdRef, cmdOK := guidance.RefusalFromError(cmdErr)
				if !cmdOK || cmdRef == nil {
					t.Fatalf("render real sqlite3 refusal failed: %v", cmdErr)
				}
				cmdRendered = cmdRef.Body
			} else {
				var outcome command.ProgramOutcome
				testutil.FailErr(t, "decode command outcome", json.Unmarshal([]byte(cmdRaw), &outcome))
				if outcome.Refusal == nil {
					t.Fatalf("real sqlite3 call produced no refusal (outcome=%+v)", outcome)
				}
				cmdCode = outcome.Refusal.Code
				cmdRendered = outcome.Refusal.Feedback
			}
			if cmdCode != tcCase.wantCode.String() {
				t.Fatalf("real sqlite3 refusal code = %q, want %q", cmdCode, tcCase.wantCode)
			}

			// Python side: real bundled Python sqlite3 call catching and swallowing the refusal
			// so the exact rendered text stands in resp.DatabaseRefusals.
			script := fmt.Sprintf(`import os, sqlite3
from pathlib import Path
try:
    con = sqlite3.connect(Path(os.environ["db"]) / %q)
    con.execute(%q)
except sqlite3.Error:
    pass
`, tcCase.dbName, tcCase.sql)
			pyArgs := map[string]any{"code": script}
			runner := &portablePythonRunner{service: svc, boundary: f.Boundary, programs: f.Runtime}
			var pyTerminal *toolrejection.ToolReject
			raw, err := f.Invoke(t, ctx, "python", pyArgs, func(callCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
				tc.Identity.Agent = "records-parity"
				tc.Identity.ToolCallID = "call-py-" + tcCase.name
				tc.Host.Databases = frame
				tc.Effects.ReportTerminalStop = func(stop *toolrejection.ToolReject) { pyTerminal = stop }
				tc.Effects.RenderRefusal = renderViaPlane("python", pyArgs)
				return runner.Run(callCtx, args, tc)
			})
			testutil.FailErr(t, "run python", err)
			if pyTerminal != nil {
				t.Fatalf("caught python refusal must not produce terminal stop: %+v", pyTerminal)
			}
			var resp portablepython.ToolResponse
			testutil.FailErr(t, "decode python response", json.Unmarshal([]byte(raw), &resp))
			if resp.DatabaseRefusals == nil || len(resp.DatabaseRefusals.Entries) != 1 {
				t.Fatalf("DatabaseRefusals = %+v, want 1 refusal", resp.DatabaseRefusals)
			}
			gotRef := resp.DatabaseRefusals.Entries[0]
			if gotRef.Count != 1 {
				t.Fatalf("python refusal count = %d, want 1", gotRef.Count)
			}
			if gotRef.Code != tcCase.wantCode.String() {
				t.Fatalf("python refusal code = %q, want %q", gotRef.Code, tcCase.wantCode)
			}
			// Compare the rendered sections from the real sqlite3 call and
			// Python: Cause, Fix (including live DatabaseRecovery roots), and
			// Code must match identically, and both must carry State.
			for _, prefix := range []string{"Cause: ", "Fix: ", "Code: "} {
				cmdLine := lineWithPrefix(cmdRendered, prefix)
				pyLine := lineWithPrefix(gotRef.Text, prefix)
				if cmdLine == "" || pyLine == "" || cmdLine != pyLine {
					t.Fatalf("real sqlite3 vs python %q differ:\n  sqlite3: %q\n  python:  %q\n--- sqlite3 ---\n%s\n--- python ---\n%s",
						prefix, cmdLine, pyLine, cmdRendered, gotRef.Text)
				}
			}
			if !strings.Contains(gotRef.Text, "State:") || !strings.Contains(cmdRendered, "State:") {
				t.Fatalf("rendered refusal missing State:\n--- sqlite3 ---\n%s\n--- python ---\n%s", cmdRendered, gotRef.Text)
			}
		})
	}
}

// TestPythonDatabaseRefusalCells covers all five caught/uncaught/multi-refusal
// cells: caught and repaired (ends 0), caught and swallowed, caught then
// another error, not caught, and two different refusals.
func TestPythonDatabaseRefusalCells(t *testing.T) {
	svc := bundledPythonService(t)
	ctx, parity := newRecordsParityFixture(t)
	f, _, frame, _ := recordsFixture(t, []string{"root"})
	ctx = sandbox.WithSessionID(curationctx.WithSession(ctx, curationctx.Session{SessionID: f.Session, Mode: "agent"}), f.Session)
	f.Runtime.Executor.Rejections.SetBlockPlane(parity.plane)
	effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "new command effects", err)
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{
			ID:             "records-parity",
			Tools:          map[string]bool{"command": true, "python": true},
			CommandEffects: effects,
		}}
	})
	t.Cleanup(func() { f.Boundary.SetProfileSource(nil) })

	runPy := func(t *testing.T, name, script string) (portablepython.ToolResponse, *toolrejection.ToolReject) {
		t.Helper()
		pyArgs := map[string]any{"code": script}
		runner := &portablePythonRunner{service: svc, boundary: parity.boundary, programs: f.Runtime}
		var terminalStop *toolrejection.ToolReject
		raw, err := f.Invoke(t, ctx, "python", pyArgs, func(callCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Identity.Agent = "records-parity"
			tc.Identity.ToolCallID = "call-cell-" + name
			tc.Host.Databases = frame
			tc.Effects.ReportTerminalStop = func(stop *toolrejection.ToolReject) { terminalStop = stop }
			tc.Effects.RenderRefusal = func(renderCtx context.Context, rej *toolrejection.ToolReject) error {
				return parity.plane.RejectObservation(renderCtx, "python", "records-parity", pyArgs, rej)
			}
			return runner.Run(callCtx, args, tc)
		})
		testutil.FailErr(t, "run python "+name, err)
		var resp portablepython.ToolResponse
		testutil.FailErr(t, "decode python response "+name, json.Unmarshal([]byte(raw), &resp))
		return resp, terminalStop
	}

	t.Run("caught-and-repaired", func(t *testing.T) {
		resp, stop := runPy(t, "caught-and-repaired", `import os, sqlite3
from pathlib import Path
con = sqlite3.connect(Path(os.environ["db"]) / "records.db")
try:
    con.execute("CREATE TABLE forbidden_py(x TEXT)")
except sqlite3.Error:
    row = con.execute("SELECT 42").fetchone()
    print(f"repaired={row[0]}")
`)
		if stop != nil {
			t.Fatalf("caught-and-repaired produced terminal stop: %+v", stop)
		}
		if resp.ExitCode != 0 || !resp.CleanCompletion {
			t.Fatalf("expected clean exit 0, got exit=%d clean=%v stderr=%q", resp.ExitCode, resp.CleanCompletion, resp.Stderr)
		}
		if strings.TrimSpace(resp.Stdout) != "repaired=42" {
			t.Fatalf("stdout = %q, want repaired=42", resp.Stdout)
		}
		if resp.DatabaseRefusals == nil || len(resp.DatabaseRefusals.Entries) != 1 || resp.DatabaseRefusals.Entries[0].Code != policycode.CommandRecordsReadOnly.String() || resp.DatabaseRefusals.Entries[0].Count != 1 {
			t.Fatalf("DatabaseRefusals = %+v, want 1 COMMAND_RECORDS_READ_ONLY (count 1)", resp.DatabaseRefusals)
		}
		if !strings.Contains(resp.DatabaseRefusals.Entries[0].Text, "Code: "+policycode.CommandRecordsReadOnly.String()) {
			t.Fatalf("DatabaseRefusals.Entries[0].Text missing Code:\n%s", resp.DatabaseRefusals.Entries[0].Text)
		}
	})

	t.Run("caught-and-repaired-printed-not-repeated", func(t *testing.T) {
		resp, stop := runPy(t, "caught-and-repaired-printed", `import os, sqlite3
from pathlib import Path
con = sqlite3.connect(Path(os.environ["db"]) / "records.db")
try:
    con.execute("CREATE TABLE forbidden_py(x TEXT)")
except sqlite3.Error as e:
    print(e)
    row = con.execute("SELECT 42").fetchone()
    print(f"repaired={row[0]}")
`)
		if stop != nil {
			t.Fatalf("caught-and-repaired-printed produced terminal stop: %+v", stop)
		}
		if resp.ExitCode != 0 || !resp.CleanCompletion {
			t.Fatalf("expected clean exit 0, got exit=%d clean=%v", resp.ExitCode, resp.CleanCompletion)
		}
		if !strings.Contains(resp.Stdout, "Code: "+policycode.CommandRecordsReadOnly.String()) || !strings.Contains(resp.Stdout, "repaired=42") {
			t.Fatalf("stdout missing rendered refusal or repaired result:\n%s", resp.Stdout)
		}
		if resp.DatabaseRefusals != nil {
			t.Fatalf("refusal already standing whole in stdout must not repeat in DatabaseRefusals: %+v", resp.DatabaseRefusals)
		}
	})

	t.Run("caught-and-swallowed", func(t *testing.T) {
		resp, stop := runPy(t, "caught-and-swallowed", `import os, sqlite3
from pathlib import Path
con = sqlite3.connect(Path(os.environ["db"]) / "records.db")
try:
    con.execute("CREATE TABLE forbidden_py(x TEXT)")
except sqlite3.Error:
    print("swallowed")
`)
		if stop != nil {
			t.Fatalf("caught-and-swallowed produced terminal stop: %+v", stop)
		}
		if resp.ExitCode != 0 || !resp.CleanCompletion {
			t.Fatalf("expected clean exit 0, got exit=%d clean=%v", resp.ExitCode, resp.CleanCompletion)
		}
		if resp.DatabaseRefusals == nil || len(resp.DatabaseRefusals.Entries) != 1 || resp.DatabaseRefusals.Entries[0].Code != policycode.CommandRecordsReadOnly.String() {
			t.Fatalf("DatabaseRefusals = %+v, want 1 COMMAND_RECORDS_READ_ONLY", resp.DatabaseRefusals)
		}
	})

	t.Run("caught-then-another-error", func(t *testing.T) {
		resp, stop := runPy(t, "caught-then-another-error", `import os, sqlite3
from pathlib import Path
con = sqlite3.connect(Path(os.environ["db"]) / "records.db")
try:
    con.execute("CREATE TABLE forbidden_py(x TEXT)")
except sqlite3.Error:
    pass
_ = 1 / 0
`)
		if stop != nil {
			t.Fatalf("caught-then-another-error must not overwrite cause with terminal stop: %+v", stop)
		}
		if resp.ExitCode == 0 {
			t.Fatalf("expected non-zero exit from ZeroDivisionError, got 0")
		}
		if !strings.Contains(resp.Stderr, "ZeroDivisionError") {
			t.Fatalf("stderr missing real cause ZeroDivisionError:\n%s", resp.Stderr)
		}
		if resp.DatabaseRefusals == nil || len(resp.DatabaseRefusals.Entries) != 1 || resp.DatabaseRefusals.Entries[0].Code != policycode.CommandRecordsReadOnly.String() {
			t.Fatalf("DatabaseRefusals = %+v, want earlier COMMAND_RECORDS_READ_ONLY", resp.DatabaseRefusals)
		}
	})

	t.Run("not-caught", func(t *testing.T) {
		resp, stop := runPy(t, "not-caught", `import os, sqlite3
from pathlib import Path
con = sqlite3.connect(Path(os.environ["db"]) / "records.db")
con.execute("CREATE TABLE forbidden_py(x TEXT)")
`)
		if stop != nil {
			t.Fatalf("uncaught database refusal must keep program's own status, not terminal stop: %+v", stop)
		}
		if resp.ExitCode == 0 {
			t.Fatalf("expected non-zero exit for uncaught exception, got 0")
		}
		if !strings.Contains(resp.Stderr, "Code: "+policycode.CommandRecordsReadOnly.String()) || !strings.Contains(resp.Stderr, "State:") {
			t.Fatalf("uncaught stderr missing full rendered refusal:\n%s", resp.Stderr)
		}
		if resp.DatabaseRefusals != nil {
			t.Fatalf("uncaught refusal already whole in stderr must not repeat in DatabaseRefusals: %+v", resp.DatabaseRefusals)
		}
	})
}

// TestPythonDatabaseTwoDifferentRefusals verifies that multiple refusals are
// recorded in order and any refusal already printed whole is not repeated.
func TestPythonDatabaseTwoDifferentRefusals(t *testing.T) {
	svc := bundledPythonService(t)
	ctx, parity := newRecordsParityFixture(t)
	f, _, frame, _ := recordsFixture(t, []string{"root"})

	runPy := func(t *testing.T, name, script string) (portablepython.ToolResponse, *toolrejection.ToolReject) {
		t.Helper()
		pyArgs := map[string]any{"code": script}
		runner := &portablePythonRunner{service: svc, boundary: parity.boundary, programs: f.Runtime}
		var terminalStop *toolrejection.ToolReject
		raw, err := f.Invoke(t, ctx, "python", pyArgs, func(callCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Identity.Agent = "records-parity"
			tc.Identity.ToolCallID = "call-cell-" + name
			tc.Host.Databases = frame
			tc.Effects.ReportTerminalStop = func(stop *toolrejection.ToolReject) { terminalStop = stop }
			tc.Effects.RenderRefusal = func(renderCtx context.Context, rej *toolrejection.ToolReject) error {
				return parity.plane.RejectObservation(renderCtx, "python", "records-parity", pyArgs, rej)
			}
			return runner.Run(callCtx, args, tc)
		})
		testutil.FailErr(t, "run python "+name, err)
		var resp portablepython.ToolResponse
		testutil.FailErr(t, "decode python response "+name, json.Unmarshal([]byte(raw), &resp))
		return resp, terminalStop
	}

	resp, stop := runPy(t, "two-different-refusals", `import os, sqlite3
from pathlib import Path
con = sqlite3.connect(Path(os.environ["db"]) / "records.db")
try:
    con.execute("CREATE TABLE forbidden_py(x TEXT)")
except sqlite3.Error:
    pass
try:
    con.execute("SELECT 1 FROM no_such_table_here")
except sqlite3.Error:
    pass
print("done")
`)
	if stop != nil {
		t.Fatalf("two-different-refusals produced terminal stop: %+v", stop)
	}
	if resp.ExitCode != 0 || !resp.CleanCompletion {
		t.Fatalf("expected clean exit 0, got exit=%d clean=%v", resp.ExitCode, resp.CleanCompletion)
	}
	if resp.DatabaseRefusals == nil || len(resp.DatabaseRefusals.Entries) != 2 {
		t.Fatalf("DatabaseRefusals = %+v, want 2 refusals in order", resp.DatabaseRefusals)
	}
	if resp.DatabaseRefusals.Entries[0].Code != policycode.CommandRecordsReadOnly.String() || resp.DatabaseRefusals.Entries[1].Code != policycode.CommandDatabaseStopped.String() {
		t.Fatalf("refusal order = [%s, %s], want [%s, %s]",
			resp.DatabaseRefusals.Entries[0].Code, resp.DatabaseRefusals.Entries[1].Code,
			policycode.CommandRecordsReadOnly, policycode.CommandDatabaseStopped)
	}

	// When the first refusal is printed whole and the second is swallowed, only the second stands in DatabaseRefusals.
	resp2, stop2 := runPy(t, "two-different-first-printed", `import os, sqlite3
from pathlib import Path
con = sqlite3.connect(Path(os.environ["db"]) / "records.db")
try:
    con.execute("CREATE TABLE forbidden_py(x TEXT)")
except sqlite3.Error as e:
    print(e)
try:
    con.execute("SELECT 1 FROM no_such_table_here")
except sqlite3.Error:
    pass
`)
	if stop2 != nil {
		t.Fatalf("two-different-first-printed produced terminal stop: %+v", stop2)
	}
	if resp2.DatabaseRefusals == nil || len(resp2.DatabaseRefusals.Entries) != 1 || resp2.DatabaseRefusals.Entries[0].Code != policycode.CommandDatabaseStopped.String() {
		t.Fatalf("DatabaseRefusals = %+v, want only the unprinted second refusal", resp2.DatabaseRefusals)
	}
}

// TestPythonDatabaseRefusalDeduplicationAndCap verifies that repeated database
// refusals are deduplicated while running (first-seen order with counts) and
// bounded by the inline output budget with omitted distinct refusals reported.
func TestPythonDatabaseRefusalDeduplicationAndCap(t *testing.T) {
	svc := bundledPythonService(t)
	ctx, parity := newRecordsParityFixture(t)
	f, _, frame, _ := recordsFixture(t, []string{"root"})

	runPy := func(t *testing.T, name, script string) (portablepython.ToolResponse, *toolrejection.ToolReject) {
		t.Helper()
		pyArgs := map[string]any{"code": script}
		runner := &portablePythonRunner{service: svc, boundary: parity.boundary, programs: f.Runtime}
		var terminalStop *toolrejection.ToolReject
		raw, err := f.Invoke(t, ctx, "python", pyArgs, func(callCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Identity.Agent = "records-parity"
			tc.Identity.ToolCallID = "call-dedup-" + name
			tc.Host.Databases = frame
			tc.Effects.ReportTerminalStop = func(stop *toolrejection.ToolReject) { terminalStop = stop }
			tc.Effects.RenderRefusal = func(renderCtx context.Context, rej *toolrejection.ToolReject) error {
				return parity.plane.RejectObservation(renderCtx, "python", "records-parity", pyArgs, rej)
			}
			return runner.Run(callCtx, args, tc)
		})
		testutil.FailErr(t, "run python "+name, err)
		var resp portablepython.ToolResponse
		testutil.FailErr(t, "decode python response "+name, json.Unmarshal([]byte(raw), &resp))
		return resp, terminalStop
	}

	t.Run("one-repeated-5000-times", func(t *testing.T) {
		resp, stop := runPy(t, "repeat-5000", `import os, sqlite3
from pathlib import Path
target = Path(os.environ["db"]) / "does-not-exist.db"
for _ in range(5000):
    try:
        sqlite3.connect(target)
    except sqlite3.Error:
        pass
print("ok")
`)
		if stop != nil {
			t.Fatalf("repeat-5000 produced terminal stop: %+v", stop)
		}
		if resp.ExitCode != 0 || !resp.CleanCompletion {
			t.Fatalf("expected clean exit 0, got exit=%d clean=%v stderr=%q", resp.ExitCode, resp.CleanCompletion, resp.Stderr)
		}
		if resp.DatabaseRefusals == nil || len(resp.DatabaseRefusals.Entries) != 1 || resp.DatabaseRefusals.Omitted != 0 {
			t.Fatalf("DatabaseRefusals = %+v, want 1 entry and 0 omitted", resp.DatabaseRefusals)
		}
		got := resp.DatabaseRefusals.Entries[0]
		if got.Code != policycode.CommandDatabaseNameUnknown.String() || got.Count != 5000 {
			t.Fatalf("entry = %+v, want code=%s count=5000", got, policycode.CommandDatabaseNameUnknown)
		}
	})

	t.Run("two-different-alternating", func(t *testing.T) {
		resp, stop := runPy(t, "alternating", `import os, sqlite3
from pathlib import Path
con = sqlite3.connect(Path(os.environ["db"]) / "records.db")
for _ in range(40):
    try:
        con.execute("CREATE TABLE forbidden_py(x TEXT)")
    except sqlite3.Error:
        pass
    try:
        con.execute("SELECT 1 FROM no_such_table_here")
    except sqlite3.Error:
        pass
print("ok")
`)
		if stop != nil {
			t.Fatalf("alternating produced terminal stop: %+v", stop)
		}
		if resp.ExitCode != 0 || !resp.CleanCompletion {
			t.Fatalf("expected clean exit 0, got exit=%d clean=%v stderr=%q", resp.ExitCode, resp.CleanCompletion, resp.Stderr)
		}
		if resp.DatabaseRefusals == nil || len(resp.DatabaseRefusals.Entries) != 2 || resp.DatabaseRefusals.Omitted != 0 {
			t.Fatalf("DatabaseRefusals = %+v, want 2 entries and 0 omitted", resp.DatabaseRefusals)
		}
		first, second := resp.DatabaseRefusals.Entries[0], resp.DatabaseRefusals.Entries[1]
		if first.Code != policycode.CommandRecordsReadOnly.String() || first.Count != 40 {
			t.Fatalf("first entry = %+v, want COMMAND_RECORDS_READ_ONLY count=40", first)
		}
		if second.Code != policycode.CommandDatabaseStopped.String() || second.Count != 40 {
			t.Fatalf("second entry = %+v, want COMMAND_DATABASE_STOPPED count=40", second)
		}
	})

	t.Run("distinct-exceeding-cap", func(t *testing.T) {
		const budget = 2048
		cappedSvc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{
			ScratchRoot:       t.TempDir(),
			InlineBudgetBytes: budget,
		})
		testutil.FailErr(t, "new capped bundled Python service", err)
		t.Cleanup(func() {
			testutil.FailErr(t, "close capped bundled Python", cappedSvc.Close(context.WithoutCancel(t.Context())))
		})

		pyArgs := map[string]any{"code": `import os, sqlite3
from pathlib import Path
con = sqlite3.connect(Path(os.environ["db"]) / "records.db")
for i in range(20):
    try:
        con.execute(f"SELECT 1 FROM t_{i:04d}_missing")
    except sqlite3.Error:
        pass
print("ok")
`}
		runner := &portablePythonRunner{service: cappedSvc, boundary: parity.boundary, programs: f.Runtime}
		var stop *toolrejection.ToolReject
		raw, err := f.Invoke(t, ctx, "python", pyArgs, func(callCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Identity.Agent = "records-parity"
			tc.Identity.ToolCallID = "call-dedup-exceed-cap"
			tc.Host.Databases = frame
			tc.Effects.ReportTerminalStop = func(s *toolrejection.ToolReject) { stop = s }
			tc.Effects.RenderRefusal = func(renderCtx context.Context, rej *toolrejection.ToolReject) error {
				return parity.plane.RejectObservation(renderCtx, "python", "records-parity", pyArgs, rej)
			}
			return runner.Run(callCtx, args, tc)
		})
		testutil.FailErr(t, "run python exceed-cap", err)
		var resp portablepython.ToolResponse
		testutil.FailErr(t, "decode python response exceed-cap", json.Unmarshal([]byte(raw), &resp))
		if stop != nil {
			t.Fatalf("exceed-cap produced terminal stop: %+v", stop)
		}
		if resp.ExitCode != 0 || !resp.CleanCompletion {
			t.Fatalf("expected clean exit 0, got exit=%d clean=%v stderr=%q", resp.ExitCode, resp.CleanCompletion, resp.Stderr)
		}
		if resp.DatabaseRefusals == nil || len(resp.DatabaseRefusals.Entries) == 0 || resp.DatabaseRefusals.Omitted == 0 {
			t.Fatalf("DatabaseRefusals = %+v, want non-empty entries and omitted > 0", resp.DatabaseRefusals)
		}
		if len(resp.DatabaseRefusals.Entries)+resp.DatabaseRefusals.Omitted != 20 {
			t.Fatalf("kept (%d) + omitted (%d) = %d, want 20",
				len(resp.DatabaseRefusals.Entries), resp.DatabaseRefusals.Omitted,
				len(resp.DatabaseRefusals.Entries)+resp.DatabaseRefusals.Omitted)
		}
		totalBytes := 0
		for _, entry := range resp.DatabaseRefusals.Entries {
			totalBytes += len(entry.Text)
			if entry.Count != 1 {
				t.Fatalf("distinct entry count = %d, want 1", entry.Count)
			}
		}
		if totalBytes > budget {
			t.Fatalf("retained refusal text bytes = %d, exceeds budget %d", totalBytes, budget)
		}
	})
}

// TestPythonEffectsCountsDatabaseOutcomesWithoutDoubleCounting verifies
// pythonEffects counts published, refused-at-publishing, discarded, and
// records-only database outcomes without double-counting staged commits.
func TestPythonEffectsCountsDatabaseOutcomesWithoutDoubleCounting(t *testing.T) {
	cases := []struct {
		name          string
		resp          *portablepython.ToolResponse
		wantCompleted int
		wantUncertain int
	}{
		{
			name: "published",
			resp: &portablepython.ToolResponse{
				Databases: &portablepython.DatabaseSettlement{
					Outcome:      portablepython.DatabasePublished,
					Roots:        1,
					RootOutcomes: []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished}},
				},
				DatabaseEffects: portablepython.DatabaseEffects{Confirmed: 0},
			},
			wantCompleted: 1,
			wantUncertain: 0,
		},
		{
			name: "refused-at-publishing",
			resp: &portablepython.ToolResponse{
				Databases: &portablepython.DatabaseSettlement{
					Outcome:      portablepython.DatabaseRefused,
					Roots:        1,
					RootOutcomes: []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabaseRefused}},
				},
				DatabaseEffects: portablepython.DatabaseEffects{Confirmed: 0},
			},
			wantCompleted: 0,
			wantUncertain: 0,
		},
		{
			name: "discarded",
			resp: &portablepython.ToolResponse{
				Databases: &portablepython.DatabaseSettlement{
					Outcome:      portablepython.DatabaseDiscarded,
					Roots:        1,
					RootOutcomes: []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabaseDiscarded}},
				},
				DatabaseEffects: portablepython.DatabaseEffects{Confirmed: 0},
			},
			wantCompleted: 0,
			wantUncertain: 0,
		},
		{
			name: "records-only",
			resp: &portablepython.ToolResponse{
				DatabaseEffects: portablepython.DatabaseEffects{Confirmed: 1},
			},
			wantCompleted: 1,
			wantUncertain: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			completed, uncertain := pythonEffects(tc.resp)
			if completed != tc.wantCompleted || uncertain != tc.wantUncertain {
				t.Fatalf("pythonEffects = (%d, %d), want (%d, %d)", completed, uncertain, tc.wantCompleted, tc.wantUncertain)
			}
		})
	}
}

// Verify worker citation refusal renders identically for python and command
// through the same renderer.
func TestPythonWorkerEvidenceHandleUnknownRendersFullRefusal(t *testing.T) {
	ctx, parity := newRecordsParityFixture(t)
	coded := &recordrelations.RequestRefusedError{
		Code: policycode.WorkerEvidenceHandleUnknown,
		Data: map[string]any{
			"offender_count":           1,
			"offenders_omitted":        0,
			"offenders_sample":         "src/app.go:4",
			"citations_other_text":     []string{`src/app.go:4 ("return false") (read#1: "return true")`},
			"session_role":             "worker",
			"unobserved_cited_handles": []string{"src/app.go:4"},
		},
	}
	wrapped := &shell.StatementError{Index: 1, Err: coded}
	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-parity"
	tc.Identity.Agent = "records-parity"
	tc.Host.Databases = parity.tc.Host.Databases
	tc.Effects.RenderRefusal = func(callCtx context.Context, rej *toolrejection.ToolReject) error {
		return parity.plane.RejectObservation(callCtx, "python", "records-parity", map[string]any{"code": "pass"}, rej)
	}

	ref := databaseGuestRefusalDetail(parity.boundary, tc, parity.tc.Host.Databases)(ctx, recordrelations.RecordsName, shell.Result{Status: 1}, wrapped)
	if ref.Code != policycode.WorkerEvidenceHandleUnknown.String() {
		t.Fatalf("code = %q, want %q", ref.Code, policycode.WorkerEvidenceHandleUnknown)
	}
	for _, want := range []string{"State:", "Cause:", "Why:", "Fix:", "Next:", "src/app.go:4", "return true", "Code: WORKER_EVIDENCE_HANDLE_UNKNOWN"} {
		if !strings.Contains(ref.Text, want) {
			t.Fatalf("rendered python refusal missing %q:\n%s", want, ref.Text)
		}
	}
	// Ensure shell renders the exact same text.
	cmdStop := databaseStopForError(tc, parity.boundary, parity.tc.Host.Databases, &parity.entry, shell.Kind(wrapped), wrapped, shell.Result{Status: 1}, true)
	cmdStop.Data["tool"] = toolcontract.ToolCommand
	cmdStop.Data["command_execution"] = string(toolcontract.CommandExecutionObserved)
	cmdStop.Data["program_executed_children"] = int64(1)
	cmdStop.Data["program_completed_effects"] = int64(0)
	cmdStop.Data["program_uncertain_effects"] = int64(0)
	cmdErr := parity.plane.RejectObservation(ctx, "command", "records-parity", map[string]any{"command": "sqlite3"}, cmdStop)
	cmdRef, ok := guidance.RefusalFromError(cmdErr)
	if !ok || cmdRef == nil {
		t.Fatalf("render command refusal: %v", cmdErr)
	}
	if ref.Text != cmdRef.Body {
		t.Fatalf("python and command WORKER_EVIDENCE_HANDLE_UNKNOWN differ:\n--- command ---\n%s\n--- python ---\n%s", cmdRef.Body, ref.Text)
	}
}

func lineWithPrefix(body, prefix string) string {
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	return ""
}
