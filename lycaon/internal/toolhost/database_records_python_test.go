package toolhost

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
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
		Authorize:     func(context.Context, string) error { return nil },
		Close:         func() error { return nil },
	}, nil
}

func (parityRecordsBroker) Guard(_ context.Context, _ []string, fn func() error) error { return fn() }

type parityBudget struct{}

func (parityBudget) Reserve(context.Context, string, int64) (func(), error) {
	return func() {}, nil
}

// TestRecordsRefusalParityBetweenCommandAndPython verifies that for every
// records refusal code, the command route and the Portable Python route
// produce the exact same rejection code, structured facts, live recovery
// facts, and rendered policy explanation + next steps.
func TestRecordsRefusalParityBetweenCommandAndPython(t *testing.T) {
	testutil.FailErr(t, "anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "oar loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "effective policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "hint config", err)
	plane := &toolfeedback.BlockPlane{
		Pipeline: pipeline,
		Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(cfg), nil),
	}

	f, _, frame, _ := recordsFixture(t, []string{"root"})
	recEntry, err := frame.Lookup(workspace.RecordsName)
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

	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-parity"
	tc.Identity.Agent = "records-parity"
	tc.Host.Databases = frame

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
	ctx = toolreach.WithRequest(ctx, reach)

	// Produce real shell.RecordsReadOnly errors through shell.Run.
	_, roRecordsDBErr := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "CREATE TABLE notes(x TEXT)"},
		Broker: parityRecordsBroker{},
		Budget: parityBudget{},
	})
	if shell.Kind(roRecordsDBErr) != shell.RecordsReadOnly {
		t.Fatalf("expected RecordsReadOnly for CREATE TABLE on records.db, got %v", roRecordsDBErr)
	}
	_, roRelationErr := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "DELETE FROM observations"},
		Broker: parityRecordsBroker{},
		Budget: parityBudget{},
	})
	if shell.Kind(roRelationErr) != shell.RecordsReadOnly {
		t.Fatalf("expected RecordsReadOnly for DELETE FROM observations, got %v", roRelationErr)
	}

	cases := []struct {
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
					Reason:   "scope_widening",
				},
			},
			code: policycode.CommandRecordsNotAvailable,
		},
		{
			name:   "read-only-records-db",
			reason: shell.RecordsReadOnly,
			err:    roRecordsDBErr,
			code:   policycode.CommandRecordsReadOnly,
		},
		{
			name:   "read-only-relation",
			reason: shell.RecordsReadOnly,
			err:    roRelationErr,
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
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cmdStop := DatabaseStop(c.reason, c.err, shell.Result{Status: 1})
			if rel, ok := shell.RecoveryTarget(c.reason, c.err); ok {
				cmdStop.DatabaseRecovery = projectpaths.DatabaseRecovery(tc, f.Boundary, &recEntry, rel)
			}
			pyStop := pythonRecordsStop(tc, f.Boundary, c.reason, c.err)

			if cmdStop.Code != c.code || pyStop.Code != c.code {
				t.Fatalf("codes differ: cmd=%q py=%q want=%q", cmdStop.Code, pyStop.Code, c.code)
			}
			if token := databaseGuestRefusal(c.err); token != c.code.String() {
				t.Fatalf("guest exception token = %q, want %q", token, c.code)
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

			cmdErr := plane.RejectObservation(ctx, "command", "records-parity", map[string]any{"command": "sqlite3"}, cloneReject(cmdStop))
			pyErr := plane.RejectObservation(ctx, "python", "records-parity", map[string]any{"code": "pass"}, cloneReject(pyStop))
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

// TestPythonObservedRefusalsWithholdCausalTerminalStop verifies at the response
// boundary that host-observed records refusals never synthesize a causal
// terminal stop, while host-proven latched CopyRefused does.
func TestPythonObservedRefusalsWithholdCausalTerminalStop(t *testing.T) {
	f, _, frame, _ := recordsFixture(t, []string{"root"})
	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-obs"
	tc.Identity.Agent = "records-parity"
	tc.Host.Databases = frame

	obsResp := &portablepython.ToolResponse{ExitCode: 1, Workspace: portablepython.WorkspaceUsage{Refused: 1}}
	if tr, code := resolvePythonTerminalReject(obsResp, tc, f.Boundary); tr != nil || code != "" {
		t.Fatalf("observed records refusal synthesized causal stop: tr=%+v code=%q", tr, code)
	}

	copyResp := &portablepython.ToolResponse{
		ExitCode:    0,
		CopyRefused: &shell.CopyRefusedError{Relations: []string{"messages"}, Target: "notes"},
	}
	tr, code := resolvePythonTerminalReject(copyResp, tc, f.Boundary)
	if tr == nil || code != policycode.CommandRecordsCopyRefused.String() || tr.DatabaseRecovery == nil {
		t.Fatalf("host-proven CopyRefused stop = (%+v, %q), want COMMAND_RECORDS_COPY_REFUSED with DatabaseRecovery", tr, code)
	}
}
