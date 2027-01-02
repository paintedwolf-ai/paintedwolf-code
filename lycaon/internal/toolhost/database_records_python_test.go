package toolhost

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type parityRecordsBroker struct{}

func (parityRecordsBroker) Open(_ context.Context, _ string, _ bool) (*shell.Lease, error) {
	return &shell.Lease{
		RootID:        "rec-parity",
		ReadOnly:      true,
		New:           true,
		Memory:        true,
		Records:       true,
		RecordReaders: &recordrelations.Readers{},
		Reach:         &recordrelations.Reach{Kinds: recordrelations.AllKinds()},
		Validate:      func(context.Context) error { return nil },
		Close:         func() error { return nil },
	}, nil
}

func (parityRecordsBroker) Guard(_ context.Context, _ []string, fn func() error) error { return fn() }

type parityBudget struct{}

func (parityBudget) Reserve(context.Context, string, int64) (func(), error) {
	return func() {}, nil
}

// recordsParityFixture is a records frame with the policy engine that explains
// its refusals to an agent offered both command and python.
type recordsParityFixture struct {
	plane    *toolfeedback.BlockPlane
	boundary *sandbox.Boundary
	entry    workspace.Entry
	tc       tools.ToolContext
}

func newRecordsParityFixture(t *testing.T) (context.Context, *recordsParityFixture) {
	t.Helper()
	testutil.FailErr(t, "anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "oar loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "effective policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "hint config", err)
	out := &recordsParityFixture{}
	out.plane = &toolfeedback.BlockPlane{
		Pipeline: pipeline,
		Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(cfg), nil),
	}

	f, _, frame, _ := recordsFixture(t, []string{"root"})
	out.boundary = f.Boundary
	out.entry, err = frame.Lookup(recordrelations.RecordsName)
	testutil.FailErr(t, "lookup records entry", err)

	effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "new command effects", err)
	profile := sandbox.ToolProfile{
		ID:             "records-parity",
		Tools:          map[string]bool{"command": true, "python": true},
		CommandEffects: effects,
	}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
	t.Cleanup(func() { f.Boundary.SetProfileSource(nil) })

	out.tc.Identity.SessionID = "sess-parity"
	out.tc.Identity.Agent = "records-parity"
	out.tc.Host.Databases = frame

	reach := toolreach.Offered([]string{"command", "python"}).WithSchemas(map[string]map[string]any{
		"command": {"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}},
		"python":  {"type": "object", "properties": map[string]any{"code": map[string]any{"type": "string"}, "module": map[string]any{"type": "string"}}},
	}).WithProgramTable(
		promptstest.DatabasePrograms(
			recordrelations.Reach{},
			map[string]bool{"sqlite3": true},
			map[string]map[string]bool{"sqlite3": {"query": true, "session": true}},
		),
	)
	ctx := curationctx.WithSession(t.Context(), curationctx.Session{SessionID: "sess-parity", Mode: "agent"})
	return toolreach.WithRequest(ctx, reach), out
}

// readOnlyRefusal is the error a real write to records.db ends with.
func readOnlyRefusal(t *testing.T, sql string) error {
	t.Helper()
	_, err := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", sql},
		Broker: parityRecordsBroker{},
		Budget: parityBudget{},
	})
	if shell.Kind(err) != shell.RecordsReadOnly {
		t.Fatalf("expected RecordsReadOnly for %s, got %v", sql, err)
	}
	return err
}

// Both routes give a records refusal the same code, facts, recovery and
// rendered explanation.
func TestRecordsRefusalParityBetweenCommandAndPython(t *testing.T) {
	ctx, f := newRecordsParityFixture(t)
	for _, c := range []struct {
		name   string
		reason shell.ErrorKind
		err    error
		code   policycode.Code
	}{
		{
			name:   "not-available-withheld-kind",
			reason: shell.RecordsNotAvailable,
			err: &shell.StatementError{
				Index: 1,
				Err: &recordrelations.NotAvailableError{
					Relation: recordrelations.Processes,
					Kind:     recordrelations.SandboxKind,
					Reader:   "coordinator",
				},
			},
			code: policycode.CommandRecordsNotAvailable,
		},
		{
			name:   "not-available-scope-widening",
			reason: shell.RecordsNotAvailable,
			err: &shell.StatementError{
				Index: 2,
				Err: &recordrelations.NotAvailableError{
					Relation: recordrelations.Observations,
					Kind:     recordrelations.SessionKind,
					Scope:    "project",
					Reader:   "coordinator",
				},
			},
			code: policycode.CommandRecordsNotAvailable,
		},
		{
			name:   "read-only-records-db",
			reason: shell.RecordsReadOnly,
			err:    readOnlyRefusal(t, "CREATE TABLE notes(x TEXT)"),
			code:   policycode.CommandRecordsReadOnly,
		},
		{
			name:   "read-only-relation",
			reason: shell.RecordsReadOnly,
			err:    readOnlyRefusal(t, "DELETE FROM observations"),
			code:   policycode.CommandRecordsReadOnly,
		},
		{
			name:   "filter-required",
			reason: shell.RecordsFilterRequired,
			err: &shell.StatementError{
				Index: 1,
				Err: &recordrelations.FilterRequiredError{
					Relation: recordrelations.ObservationLines,
					Column:   "handle_id",
				},
			},
			code: policycode.CommandRecordsFilterRequired,
		},
		{
			name:   "copy-refused",
			reason: shell.RecordsCopyRefused,
			err: &shell.StatementError{
				Index: 2,
				Err: &shell.CopyRefusedError{
					Relations: []string{"messages"},
					Target:    "notes",
				},
			},
			code: policycode.CommandRecordsCopyRefused,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			cmdStop := projectpaths.DatabaseStop(c.reason, c.err, shell.Result{Status: 1})
			if rel, ok := shell.RecoveryTarget(c.reason, c.err); ok {
				cmdStop.DatabaseRecovery = projectpaths.DatabaseRecovery(f.tc, f.boundary, &f.entry, rel)
			}
			pyStop := pythonRecordsStop(f.tc, f.boundary, c.reason, c.err)

			if cmdStop.Code != c.code || pyStop.Code != c.code {
				t.Fatalf("codes differ: cmd=%q py=%q want=%q", cmdStop.Code, pyStop.Code, c.code)
			}
			guestRef := databaseGuestRefusalDetail(f.boundary, f.tc, f.tc.Host.Databases)(ctx, recordrelations.RecordsName, shell.Result{Status: 1}, c.err)
			if guestRef.Code != c.code.String() || !strings.Contains(guestRef.Text, "Code: "+c.code.String()) {
				t.Fatalf("guest exception = %q %q, want rendered refusal for %q", guestRef.Code, guestRef.Text, c.code)
			}
			if !maps.EqualFunc(cmdStop.Data, pyStop.Data, equalFactValue) {
				t.Fatalf("facts differ:\ncmd=%+v\npy=%+v", cmdStop.Data, pyStop.Data)
			}
			if (cmdStop.DatabaseRecovery == nil) != (pyStop.DatabaseRecovery == nil) {
				t.Fatalf("recovery presence differs: cmd=%v py=%v", cmdStop.DatabaseRecovery != nil, pyStop.DatabaseRecovery != nil)
			}
			if cmdStop.DatabaseRecovery != nil {
				cmdRec, cmdOK := cmdStop.DatabaseRecovery(ctx, "sess-parity", "records-parity")
				pyRec, pyOK := pyStop.DatabaseRecovery(ctx, "sess-parity", "records-parity")
				if cmdOK != pyOK || cmdRec.Namespace != pyRec.Namespace || cmdRec.Relation != pyRec.Relation || cmdRec.Discovery != pyRec.Discovery || !slices.Equal(cmdRec.Roots, pyRec.Roots) {
					t.Fatalf("recovery facts differ:\ncmd=(%+v, %v)\npy=(%+v, %v)", cmdRec, cmdOK, pyRec, pyOK)
				}
			}

			cmdErr := f.plane.RejectObservation(ctx, "command", "records-parity", map[string]any{"command": "sqlite3"}, cloneReject(cmdStop))
			pyErr := f.plane.RejectObservation(ctx, "python", "records-parity", map[string]any{"code": "pass"}, cloneReject(pyStop))
			cmdRef, cmdOK := guidance.RefusalFromError(cmdErr)
			pyRef, pyOK := guidance.RefusalFromError(pyErr)
			if !cmdOK || cmdRef == nil || !pyOK || pyRef == nil {
				t.Fatalf("policy engine failed to match: cmd=(%v,%v) py=(%v,%v)", cmdErr, cmdOK, pyErr, pyOK)
			}
			if cmdRef.Body != pyRef.Body {
				t.Fatalf("rendered feedback/next-steps differ:\n--- command ---\n%s\n--- python ---\n%s", cmdRef.Body, pyRef.Body)
			}
		})
	}
}

func cloneReject(tr *toolrejection.ToolReject) *toolrejection.ToolReject {
	cp := *tr
	cp.Data = maps.Clone(tr.Data)
	return &cp
}

func equalFactValue(a, b any) bool {
	as, aOK := a.([]string)
	bs, bOK := b.([]string)
	if aOK && bOK {
		return slices.Equal(as, bs)
	}
	return a == b
}

// TestPythonObservedRefusalsSurfaceInToolResult verifies at the response
// boundary that a caught database refusal does not turn the program's ending
// into a terminal rejection, while CopyRefused still takes priority.
func TestPythonObservedRefusalsSurfaceInToolResult(t *testing.T) {
	f, _, frame, _ := recordsFixture(t, []string{"root"})
	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-obs"
	tc.Identity.Agent = "records-parity"
	tc.Host.Databases = frame

	noDetailResp := &portablepython.ToolResponse{ExitCode: 1, Workspace: portablepython.WorkspaceUsage{Refused: 1}}
	if tr := pythonTerminalRejectionForTurn(noDetailResp, tc, f.Boundary); tr != nil {
		t.Fatalf("refusal count without structured refusal synthesized stop: %+v", tr)
	}

	caughtResp := &portablepython.ToolResponse{
		ExitCode:        0,
		CleanCompletion: true,
		DatabaseEffects: portablepython.DatabaseEffects{
			Refusals: []portablepython.DatabaseRefusal{{
				Code: policycode.WorkerEvidenceHandleUnknown.String(),
				Text: "Refusal body",
				Reject: &toolrejection.ToolReject{
					Code: policycode.WorkerEvidenceHandleUnknown,
					Data: map[string]any{"offender_count": 1},
				},
			}},
		},
	}
	if caughtStop := pythonTerminalRejectionForTurn(caughtResp, tc, f.Boundary); caughtStop != nil {
		t.Fatalf("caught database refusal turned program into terminal stop: %+v", caughtStop)
	}

	copyResp := &portablepython.ToolResponse{
		ExitCode: 0,
		DatabaseEffects: portablepython.DatabaseEffects{
			CopyRefused: &shell.CopyRefusedError{Relations: []string{"messages"}, Target: "notes"},
		},
	}
	tr := pythonTerminalRejectionForTurn(copyResp, tc, f.Boundary)
	if tr == nil || tr.Code != policycode.CommandRecordsCopyRefused || tr.DatabaseRecovery == nil {
		t.Fatalf("host-proven CopyRefused stop = %+v, want COMMAND_RECORDS_COPY_REFUSED with DatabaseRecovery", tr)
	}
}

func TestDatabaseGuestRefusalUsesTheWriteFailure(t *testing.T) {
	f, _, frame, _ := recordsFixture(t, []string{"root"})
	if got := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'CREATE TABLE work(id INTEGER)'`); got.Status != 0 {
		t.Fatalf("create table: %+v", got)
	}
	tc, mem, budget, parser := recordsBrokerFixture(t, f, frame)
	dir := projectpaths.DatabaseDir(tc)
	broker, err := databaseBroker(t.Context(), tc, f.Boundary, nil, mem, frame, parser, budget, "guest-write", false)
	testutil.FailErr(t, "open read-only database", err)
	in := shell.Invocation{Broker: broker, Budget: parityBudget{}, Args: []string{filepath.Join(dir, "root.db"), "INSERT INTO work VALUES (1)"}}
	_, err = shell.Run(t.Context(), in)
	if shell.Kind(err) != shell.ReadOnly {
		t.Fatalf("write through read-only broker: %v", err)
	}
	for reason, failure := range map[shell.ErrorKind]error{shell.ReadOnly: err, shell.Interrupted: context.Canceled} {
		code, rendered := databaseGuestRefusal(failure)
		wantCause := guidance.ReasonCause(policycode.CommandDatabaseStopped.String(), map[string]any{"database_reason": string(reason)})
		if code != policycode.CommandDatabaseStopped.String() || wantCause == "" || !strings.Contains(rendered, wantCause) || !strings.Contains(rendered, "Code: "+code) {
			t.Fatalf("guest refusal for %s: code %q, rendered %q, want cause %q", reason, code, rendered, wantCause)
		}
	}
}
