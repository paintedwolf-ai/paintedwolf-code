//go:build linux || darwin

package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func recordsBrokerFixture(t *testing.T, f *programtest.Fixture, frame *workspace.Frame) (tools.ToolContext, *toolcontract.ProgramMemory, projectpaths.DatabaseBudget, *sourceparse.Parser) {
	t.Helper()
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "memory limits", err)
	mem, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "program memory", err)
	budget := projectpaths.DatabaseBudget{Memory: mem}
	parser := sourceparse.New()

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "p", SessionID: f.Session, Agent: "fixture"},
		Host:     tools.InvocationHost{Databases: frame, SessionScratchDir: t.TempDir()},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: f.Dir, IsPrimary: true}}},
	}

	return tc, mem, budget, parser
}

func TestDatabaseBrokerRequiresProfileAndPreservesConcreteType(t *testing.T) {
	ctx := t.Context()
	f, _, frame, _ := recordsFixture(t, []string{"root"})
	tc, mem, budget, parser := recordsBrokerFixture(t, f, frame)

	if _, err := databaseBroker(ctx, tc, nil, nil, mem, frame, parser, budget, "exec-1", false); !errors.Is(err, workspace.ErrUnavailable) {
		t.Fatalf("nil boundary err = %v, want ErrUnavailable", err)
	}
	unknownTC := tc
	unknownTC.Identity.Agent = "nonexistent-profile"
	if _, err := databaseBroker(ctx, unknownTC, f.Boundary, nil, mem, frame, parser, budget, "exec-2", false); !errors.Is(err, workspace.ErrUnavailable) {
		t.Fatalf("unknown profile err = %v, want ErrUnavailable", err)
	}

	broker, err := databaseBroker(ctx, tc, f.Boundary, nil, mem, frame, parser, budget, "exec-3", false)
	testutil.FailErr(t, "databaseBroker", err)

	// Wrapping the broker would hide optional interfaces such as Stager.
	rawBroker, err := frame.StoredBroker(projectpaths.DatabaseDir(tc), false, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return nil, nil, workspace.ErrUnavailable
	})
	testutil.FailErr(t, "raw StoredBroker", err)
	if reflect.TypeOf(broker) != reflect.TypeOf(rawBroker) {
		t.Fatalf("broker concrete type = %T, want %T (wrapper stripped concrete broker interfaces)", broker, rawBroker)
	}

	lease, err := broker.Open(ctx, filepath.Join(projectpaths.DatabaseDir(tc), workspace.RecordsName), true)
	testutil.FailErr(t, "open records lease", err)
	defer func() { _ = lease.Close() }()
	if lease.Reach == nil {
		t.Fatal("records lease missing Reach")
	}
	if allowed, _ := lease.Reach.CanReadObject("observations", false); !allowed {
		t.Fatal("fixture profile cannot read observations")
	}
}

// useStockRefusals renders refusals from the shipped policy copy.
func useStockRefusals(t *testing.T, f *programtest.Fixture) {
	t.Helper()
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load refusal copy", err)
	f.Runtime.Executor.Rejections.SetRejectFormatter(guidance.NewStaticRejectFormatter(hints))
}

func TestRecordsCommandScopeRealDispatcher(t *testing.T) {
	f, _, frame, _ := recordsFixture(t, []string{"root"})
	useStockRefusals(t, f)
	// Genuine host-bound installed skill directory (not named "skills", bound in Files.ReadRoots).
	installedSkillDir := filepath.Join(t.TempDir(), "host-installed-guide")
	testutil.FailErr(t, "mkdir installed skill", os.MkdirAll(installedSkillDir, 0o700))
	installedSkillFile := filepath.Join(installedSkillDir, "SKILL.md")
	testutil.FailErr(t, "write installed skill", os.WriteFile(installedSkillFile, []byte("line-one\nline-two\n"), 0o600))

	// Ordinary attached project root bearing the "skills" label/variable, NOT host-bound in Files.ReadRoots.
	fakeSkillsDir := t.TempDir()
	fakeDemoDir := filepath.Join(fakeSkillsDir, "demo")
	testutil.FailErr(t, "mkdir fake skills root", os.MkdirAll(fakeDemoDir, 0o700))
	testutil.FailErr(t, "write fake skill", os.WriteFile(filepath.Join(fakeDemoDir, "SKILL.md"), []byte("fake-skill-secret\n"), 0o600))
	testutil.FailErr(t, "write outside", os.WriteFile(filepath.Join(f.Dir, "outside.txt"), []byte("secret-outside\n"), 0o600))

	recordsProfile := sandbox.ToolProfile{
		ID:             "fixture",
		Tools:          map[string]bool{"command": true, "read": true},
		CommandEffects: toolcontract.AllCommandEffects() | toolcontract.AllCommandTokens(),
		Records:        []recordrelations.Kind{recordrelations.SessionKind, recordrelations.RootKind, recordrelations.CoordinationKind, recordrelations.ReviewKind},
		CommandScope:   recordrelations.CommandScopeRecords,
		RootRelations:  []string{"scans"},
	}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{recordsProfile} })
	defer f.Boundary.SetProfileSource(nil)

	origConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		origConfigure(tc)
		tc.Host.Databases = frame
		tc.Host.RootRecordReaders = func(string, string) *recordrelations.Readers {
			return &recordrelations.Readers{ScanRuns: func(context.Context, recordrelations.Request) ([]recordrelations.ScanRunsRow, []recordrelations.Incomplete, error) {
				return nil, nil, nil
			}}
		}
		tc.Files.ReadRoots = []string{installedSkillDir}
		tc.Source.Roots = append(tc.Source.Roots, projectroot.RootRef{ID: "fake-skills-root", Label: "skills", Variable: "skills", Path: fakeSkillsDir})
	}

	// Allowed forms under command_scope: records through the real dispatcher:
	// genuine host-bound skill works regardless of display label/path spelling.
	for _, tc := range []struct {
		script string
		want   string
	}{
		{`cat "` + installedSkillFile + `"`, "line-one\nline-two\n"},
		{`cat < "` + installedSkillFile + `"`, "line-one\nline-two\n"},
		{`head -n 1 "` + installedSkillFile + `"`, "line-one\n"},
		{`sed -n '1p' "` + installedSkillFile + `"`, "line-one\n"},
		{`sed -n -e '1p' "` + installedSkillFile + `"`, "line-one\n"},
		{`sqlite3 "$db/records.db" 'SELECT 1'`, "1\n"},
	} {
		got := callComposedProgram(t, f, tc.script)
		if got.Status != 0 || got.Stdout != tc.want {
			t.Fatalf("allowed records-scope %q: status=%d stdout=%q stderr=%q refusal=%+v", tc.script, got.Status, got.Stdout, got.Stderr, got.Refusal)
		}
	}
	if got := callComposedProgram(t, f, `sqlite3 -readonly "$db/root.db" 'SELECT COUNT(*) FROM scan_runs'`); got.Status != 0 || got.Refusal != nil || strings.TrimSpace(got.Stdout) != "0" {
		t.Fatalf("allowed root_relations scan_runs query failed: status=%d stdout=%q stderr=%q refusal=%+v", got.Status, got.Stdout, got.Stderr, got.Refusal)
	}

	// The fixture watches no query, so a wait that this scope admits fails later.
	for _, script := range []string{`wait "$db/records.db" 'SELECT 1'`, `subscribe 'SELECT 1'`} {
		if got := callComposedProgram(t, f, script); got.Refusal != nil && got.Refusal.Code == policycode.CommandRecordsNotAvailable.String() {
			t.Fatalf("records-scope %q: refusal=%+v", script, got.Refusal)
		}
	}

	// Refused forms: ordinary attached root bearing the "skills" label (including input redirect),
	// non-skill operands (including sed -n -e and cat -n), script-driven reads/writes,
	// redirects, forbidden commands, and root source tables outside root_relations.
	for _, script := range []string{
		`cat "$skills/demo/SKILL.md"`,
		`cat < "$skills/demo/SKILL.md"`,
		`sed -n -e 1p outside.txt`,
		`cat -n outside.txt "` + installedSkillFile + `"`,
		`sed -n 'r outside.txt' "` + installedSkillFile + `"`,
		`sed -n 'w out.txt' "` + installedSkillFile + `"`,
		`sed -i 's/line/LINE/' "` + installedSkillFile + `"`,
		`sed '1p' "` + installedSkillFile + `"`,
		`cat < outside.txt`,
		`cat "` + installedSkillFile + `" > out.txt`,
		`ls .`,
		`sqlite3 outside.db 'SELECT 1'`,
		`wait outside.db 'SELECT 1'`,
		`subscribe outside.db 'SELECT 1'`,
		`sqlite3 -readonly "$db/root.db" 'SELECT COUNT(*) FROM files'`,
		`sqlite3 -readonly "$db/root.db" 'SELECT * FROM definitions'`,
	} {
		got := callComposedProgram(t, f, script)
		if got.Status == 0 || got.CompletedEffects != 0 || strings.Contains(got.Stdout, "secret-outside") || strings.Contains(got.Stdout, "fake-skill-secret") {
			t.Fatalf("forbidden records-scope %q succeeded or leaked: status=%d effects=%d stdout=%q refusal=%+v", script, got.Status, got.CompletedEffects, got.Stdout, got.Refusal)
		}
		if got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsNotAvailable.String() {
			t.Fatalf("forbidden records-scope %q refusal = %+v, want COMMAND_RECORDS_NOT_AVAILABLE", script, got.Refusal)
		}
		switch script {
		case `ls .`:
			if !strings.Contains(got.Refusal.Feedback, "Command `ls` is not available in a records-only session") {
				t.Fatalf("ls refusal feedback = %q, want command refusal naming ls", got.Refusal.Feedback)
			}
		case `sqlite3 outside.db 'SELECT 1'`:
			if !strings.Contains(got.Refusal.Feedback, "This form of `sqlite3` is not available in a records-only session") || strings.Contains(got.Refusal.Feedback, "instead of `sqlite3`") {
				t.Fatalf("sqlite3 form refusal feedback = %q, want form refusal without self-contradictory advice", got.Refusal.Feedback)
			}
		case `sqlite3 -readonly "$db/root.db" 'SELECT * FROM definitions'`:
			if !strings.Contains(got.Refusal.Feedback, "definitions") || strings.Contains(got.Refusal.Feedback, "Command `sqlite3` is not available") || strings.Contains(got.Refusal.Feedback, "instead of `sqlite3`") {
				t.Fatalf("withheld relation refusal feedback = %q, want statement refusal naming definitions without claiming sqlite3 is unavailable", got.Refusal.Feedback)
			}
		}
	}
	if got := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'CREATE TABLE nope(x)'`); got.Status == 0 || got.CompletedEffects != 0 || got.Refusal == nil || got.Refusal.Code != policycode.CommandDatabaseStopped.String() || got.Refusal.Details["database_reason"] != string(shell.ReadOnly) {
		t.Fatalf("root write under records-scope: status=%d effects=%d refusal=%+v", got.Status, got.CompletedEffects, got.Refusal)
	}
}

func TestProfileWithholdsRecordsFromCommandAndGuest(t *testing.T) {
	f, _, _, _ := recordsFixture(t, []string{"root"})
	useStockRefusals(t, f)
	profile := sandbox.ToolProfile{
		ID:             "fixture",
		Tools:          map[string]bool{"command": true, "python": true},
		CommandEffects: toolcontract.AllCommandEffects(),
	}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
	defer f.Boundary.SetProfileSource(nil)
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Host.RecordReaders = &recordrelations.Readers{
			Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, []recordrelations.Incomplete, error) {
				return []recordrelations.ObservationsRow{{HandleId: "file", SessionId: f.Session, Tool: "read", Kind: "file", Status: "ok", CreatedAt: "2026-01-01T00:00:00Z"}}, nil, nil
			},
		}
	}
	const query = `sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM observations'`
	if got := callComposedProgram(t, f, query); got.Status != 0 || got.Stdout != "1\n" {
		t.Fatalf("initial observations: %+v", got)
	}
	profile.Records = []recordrelations.Kind{recordrelations.RootKind}
	if got := callComposedProgram(t, f, query); got.Status == 0 || got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsNotAvailable.String() {
		t.Fatalf("withheld observations: %+v", got)
	} else if !strings.Contains(got.Refusal.Feedback, "observations") || strings.Contains(got.Refusal.Feedback, "Command `sqlite3` is not available") {
		t.Fatalf("withheld observations feedback = %q, want statement refusal naming observations without claiming sqlite3 is unavailable", got.Refusal.Feedback)
	}
	t.Run("python guest", func(t *testing.T) { checkGuestRecords(t, f) })
	profile.Records = nil
	if got := callComposedProgram(t, f, query); got.Status != 0 || got.Stdout != "1\n" {
		t.Fatalf("restored observations: %+v", got)
	}
}

func checkGuestRecords(t *testing.T, f *programtest.Fixture) {
	t.Helper()
	image, err := portablepython.DiscoverImageDir()
	if err != nil {
		bundledpython.Missing(t, false, err)
	}
	py, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "portable python service", err)
	defer func() { testutil.FailErr(t, "close portable python", py.Close(t.Context())) }()
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	guestCtx := toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, "command", "python").WithProgramTable(programs))
	runner := &portablePythonRunner{boundary: f.Boundary}
	commands := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Programs: f.Runtime}}
	commands.SetPortablePython(py)
	commands.setProgramExecutor(f.Runtime.Executor)

	guest := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as con:
    try:
        con.execute("SELECT COUNT(*) FROM observations").fetchone()
    except sqlite3.DatabaseError as err:
        assert err.host_code == "COMMAND_RECORDS_NOT_AVAILABLE", repr(err)
    else:
        raise AssertionError("withheld observations were readable")
    assert con.execute("SELECT 1").fetchone() == (1,)
`
	raw, err := f.Invoke(t, guestCtx, "python", map[string]any{"code": guest}, runner.Run)
	testutil.FailErr(t, "invoke Python guest", err)
	var out portablepython.ToolResponse
	testutil.FailErr(t, "decode Python result", json.Unmarshal([]byte(raw), &out))
	if out.ExitCode != 0 || out.Workspace.Requests == 0 {
		t.Fatalf("guest did not preserve the profile restriction: %s", raw)
	}
}
