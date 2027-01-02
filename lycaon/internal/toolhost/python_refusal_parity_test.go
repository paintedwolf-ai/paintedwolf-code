package toolhost

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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

// TestPythonDatabaseRefusalMatchesShellEvenWhenCaught runs real SQL refusals
// through the bundled Python sqlite3 module (both uncaught and caught/swallowed)
// and proves Python receives the exact same rendered refusal as the shell, from
// the same renderer, and that the tool result retains it when Python catches it.
func TestPythonDatabaseRefusalMatchesShellEvenWhenCaught(t *testing.T) {
	svc := bundledPythonService(t)
	ctx, parity := newRecordsParityFixture(t)
	f, _, frame, _ := recordsFixture(t, []string{"root"})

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
		for _, mode := range []string{"uncaught", "caught-printed", "caught-swallowed"} {
			t.Run(tcCase.name+"/"+mode, func(t *testing.T) {
				var script string
				switch mode {
				case "uncaught":
					script = fmt.Sprintf(`import os, sqlite3
from pathlib import Path
con = sqlite3.connect(Path(os.environ["db"]) / %q)
con.execute(%q)
`, tcCase.dbName, tcCase.sql)
				case "caught-printed":
					script = fmt.Sprintf(`import os, sqlite3
from pathlib import Path
try:
    con = sqlite3.connect(Path(os.environ["db"]) / %q)
    con.execute(%q)
except sqlite3.Error as e:
    print(e)
`, tcCase.dbName, tcCase.sql)
				case "caught-swallowed":
					script = fmt.Sprintf(`import os, sqlite3
from pathlib import Path
try:
    con = sqlite3.connect(Path(os.environ["db"]) / %q)
    con.execute(%q)
except sqlite3.Error:
    print("swallowed")
`, tcCase.dbName, tcCase.sql)
				}

				var terminalStop *toolrejection.ToolReject
				pyArgs := map[string]any{"code": script}
				runner := &portablePythonRunner{service: svc, boundary: parity.boundary, programs: f.Runtime}

				raw, err := f.Invoke(t, ctx, "python", pyArgs, func(callCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
					tc.Identity.Agent = "records-parity"
					tc.Identity.ToolCallID = "call-" + tcCase.name + "-" + mode
					tc.Host.Databases = frame
					tc.Effects.ReportTerminalStop = func(stop *toolrejection.ToolReject) { terminalStop = stop }
					tc.Effects.RenderRefusal = renderViaPlane("python", pyArgs)
					return runner.Run(callCtx, args, tc)
				})
				testutil.FailErr(t, "run python", err)
				var resp portablepython.ToolResponse
				testutil.FailErr(t, "decode python response", json.Unmarshal([]byte(raw), &resp))

				if terminalStop == nil {
					t.Fatalf("expected terminalStop in tool result even for mode=%s, got nil (stdout=%q stderr=%q)", mode, resp.Stdout, resp.Stderr)
				}
				if terminalStop.Code != tcCase.wantCode {
					t.Fatalf("terminalStop.Code = %q, want %q", terminalStop.Code, tcCase.wantCode)
				}

				// Render both python's terminalStop and an equivalent command stop through the exact same BlockPlane.
				pyErr := parity.plane.RejectObservation(ctx, "python", "records-parity", pyArgs, terminalStop.Clone())
				pyRef, pyOK := guidance.RefusalFromError(pyErr)
				if !pyOK || pyRef == nil {
					t.Fatalf("render python refusal failed: %v", pyErr)
				}

				cmdStop := terminalStop.Clone()
				cmdStop.Data["tool"] = toolcontract.ToolCommand
				cmdArgs := map[string]any{"command": fmt.Sprintf(`sqlite3 "$db/%s" %q`, tcCase.dbName, tcCase.sql)}
				cmdErr := parity.plane.RejectObservation(ctx, "command", "records-parity", cmdArgs, cmdStop)
				cmdRef, cmdOK := guidance.RefusalFromError(cmdErr)
				if !cmdOK || cmdRef == nil {
					t.Fatalf("render command refusal failed: %v", cmdErr)
				}

				if pyRef.Body != cmdRef.Body {
					t.Fatalf("python and shell rendered refusals differ:\n--- command ---\n%s\n--- python ---\n%s", cmdRef.Body, pyRef.Body)
				}
				if !strings.Contains(pyRef.Body, "State:") || !strings.Contains(pyRef.Body, "Code: "+tcCase.wantCode.String()) {
					t.Fatalf("rendered refusal missing State or Code:\n%s", pyRef.Body)
				}
				if mode == "caught-printed" {
					if !strings.Contains(resp.Stdout, "Code: "+tcCase.wantCode.String()) || !strings.Contains(resp.Stdout, "State:") {
						t.Fatalf("caught python exception did not carry full rendered refusal:\n%s", resp.Stdout)
					}
				}
				if mode == "uncaught" {
					if !strings.Contains(resp.Stderr, "Code: "+tcCase.wantCode.String()) || !strings.Contains(resp.Stderr, "State:") {
						t.Fatalf("uncaught python exception did not carry full rendered refusal:\n%s", resp.Stderr)
					}
				}
			})
		}
	}
}

// TestPythonFileReadRecordsObservedHandleForCitations proves that a file read
// through Python is committed to the session evidence store as a read# handle,
// tagged on the tool result with its path and line range, and grounds citations.
func TestPythonFileReadRecordsObservedHandleForCitations(t *testing.T) {
	svc := bundledPythonService(t)
	observer := &recordingSourceObserver{}
	f := programtest.New(t, programtest.Options{})
	f.Runtime.SourceObserver = observer
	runner := &portablePythonRunner{service: svc, boundary: f.Boundary, programs: f.Runtime}

	srcDir := filepath.Join(f.Dir, "src")
	testutil.FailErr(t, "mkdir src", os.MkdirAll(srcDir, 0o755))
	content := "package app\n\nfunc secretCheck() bool {\n\treturn true\n}\n"
	testutil.FailErr(t, "write app.go", os.WriteFile(filepath.Join(srcDir, "app.go"), []byte(content), 0o600))

	var deliveries []tools.SourceDeliveryTag
	raw, err := f.Invoke(t, t.Context(), "python", map[string]any{
		"code": `with open("src/app.go") as f: print(len(f.read()))`,
	}, func(callCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		tc.Identity.ToolCallID = "call-py-read-1"
		tc.Effects.Out = &tools.ToolInvocationOut{}
		out, runErr := runner.Run(callCtx, args, tc)
		deliveries = append([]tools.SourceDeliveryTag(nil), tc.Effects.Out.SourceDeliveries...)
		return out, runErr
	})
	testutil.FailErr(t, "run python file read", err)
	var pyResp portablepython.ToolResponse
	testutil.FailErr(t, "decode python file read response", json.Unmarshal([]byte(raw), &pyResp))
	if pyResp.ExitCode != 0 {
		t.Fatalf("python file read failed: exit=%d stdout=%q stderr=%q", pyResp.ExitCode, pyResp.Stdout, pyResp.Stderr)
	}

	if len(observer.records) != 1 {
		t.Fatalf("committed %d evidence records, want 1: %+v", len(observer.records), observer.records)
	}
	rec := observer.records[0]
	if rec.Handle != "read#1" || rec.Path != "src/app.go" {
		t.Fatalf("recorded evidence = %+v, want read#1 for src/app.go", rec)
	}
	if len(deliveries) != 1 {
		t.Fatalf("SourceDeliveries = %+v, want 1 tag", deliveries)
	}
	tag := deliveries[0]
	if tag.Handle != "read#1" || tag.Coverage != "src/app.go:1-5" {
		t.Fatalf("SourceDeliveryTag = %+v, want read#1 src/app.go:1-5", tag)
	}

	// Prove the recorded read#1 handle actually grounds a citation to line 4.
	ledger := evidence.AssembleLedger(observer.records)
	roots := evidence.CitationRoots{
		Roots:        []projectroot.RootRef{{ID: "root-1", Label: "root", Path: f.Dir}},
		ActiveRootID: "root-1",
	}
	resolved := evidence.Resolve(roots, evidence.Triple{
		Path:    "src/app.go",
		Line:    4,
		Excerpt: "return true",
	}, ledger, "read#1")
	if !resolved.Verdict.Grounded() || resolved.Handle != "read#1" {
		t.Fatalf("citation resolution = %+v, want grounded on read#1", resolved)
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
