//go:build linux || darwin

package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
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

func TestDatabaseBrokerFailClosedRuleGateAndConcreteType(t *testing.T) {
	ctx := t.Context()
	f, _, frame, _ := recordsFixture(t, []string{"root"})
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "memory limits", err)
	mem, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "program memory", err)
	budget := projectpaths.DatabaseBudget{Memory: mem}
	parser := sourceparse.New()

	baseTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "p", SessionID: f.Session, Agent: "fixture"},
		Host:     tools.InvocationHost{Databases: frame, SessionScratchDir: t.TempDir()},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: f.Dir, IsPrimary: true}}},
	}

	// 1. Missing boundary, missing approval gate, or unknown profile fails closed (never returns undecorated broker).
	if _, err := databaseBroker(ctx, baseTC, nil, nil, mem, frame, parser, budget, "exec-1", false); !errors.Is(err, workspace.ErrUnavailable) {
		t.Fatalf("nil boundary err = %v, want ErrUnavailable", err)
	}
	if _, err := databaseBroker(ctx, baseTC, f.Boundary, nil, mem, frame, parser, budget, "exec-1b", false); !errors.Is(err, workspace.ErrUnavailable) {
		t.Fatalf("nil approval gate err = %v, want ErrUnavailable", err)
	}
	emptyGateTC := baseTC
	emptyGateTC.Host.RecordsApprovalGate = settings.NewRuleApprovalGate(nil, settingstest.EmptySources())
	if _, err := databaseBroker(ctx, emptyGateTC, f.Boundary, nil, mem, frame, parser, budget, "exec-1c", false); err != nil {
		t.Fatalf("explicitly empty approval gate err = %v, want nil", err)
	}
	unknownTC := emptyGateTC
	unknownTC.Identity.Agent = "nonexistent-profile"
	if _, err := databaseBroker(ctx, unknownTC, f.Boundary, nil, mem, frame, parser, budget, "exec-2", false); !errors.Is(err, workspace.ErrUnavailable) {
		t.Fatalf("unknown profile err = %v, want ErrUnavailable", err)
	}

	// 2. Real RuleApprovalGate with records deny (sandbox) and ask (review).
	rulesPath := filepath.Join(t.TempDir(), "approvals.yaml")
	rulesYAML := "rules:\n  - category: records\n    pattern: sandbox\n    effect: deny\n  - category: records\n    pattern: review\n    effect: ask\n"
	testutil.FailErr(t, "write approvals.yaml", os.WriteFile(rulesPath, []byte(rulesYAML), 0o600))
	store, err := settings.NewApprovalStoreAt(rulesPath)
	testutil.FailErr(t, "approval store", err)
	defer store.Close()
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())

	tc := baseTC
	tc.Host.RecordsApprovalGate = gate
	var askPrompts atomic.Int32
	tc.Host.RecordsAdmitAsk = func(_ context.Context, kinds []recordrelations.Kind, _ []recordrelations.Name) error {
		if slices.Equal(kinds, []recordrelations.Kind{recordrelations.ReviewKind}) {
			askPrompts.Add(1)
			return nil
		}
		return errors.New("unexpected ask kinds")
	}

	broker, err := databaseBroker(ctx, tc, f.Boundary, nil, mem, frame, parser, budget, "exec-3", false)
	testutil.FailErr(t, "databaseBroker with RuleApprovalGate", err)

	// Preserves concrete *workspace.broker type (does not strip optional interfaces such as Stager).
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
	if allowed, _ := lease.Reach.CanReadObject("processes", false); allowed {
		t.Fatal("sandbox deny rule did not withhold processes")
	}
	if !lease.Reach.NeedsApproval(recordrelations.ReviewKind) {
		t.Fatal("review ask rule not wired into Reach.AskKinds")
	}
	if err := lease.Reach.CheckAskScope(ctx, []recordrelations.Kind{recordrelations.ReviewKind}, []recordrelations.Name{recordrelations.ReviewRuns}); err != nil {
		t.Fatalf("approved ask failed: %v", err)
	}
	if askPrompts.Load() != 1 {
		t.Fatalf("ask prompts = %d, want 1", askPrompts.Load())
	}
}

func TestRecordsCommandScopeRealDispatcher(t *testing.T) {
	f, _, frame, _ := recordsFixture(t, []string{"root"})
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
		CommandEffects: toolcontract.AllCommandEffects(),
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
	if got := callComposedProgram(t, f, `sqlite3 -readonly "$db/root.db" 'SELECT COUNT(*) FROM scan_runs'`); got.Refusal != nil && got.Refusal.Code == policycode.CommandRecordsNotAvailable.String() {
		t.Fatalf("allowed root_relations scan_runs query withheld: status=%d refusal=%+v", got.Status, got.Refusal)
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
	}
	if got := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'CREATE TABLE nope(x)'`); got.Status == 0 || got.CompletedEffects != 0 || got.Refusal == nil || got.Refusal.Code != policycode.CommandDatabaseStopped.String() || got.Refusal.Details["database_kind"] != string(shell.ReadOnly) {
		t.Fatalf("root write under records-scope: status=%d effects=%d refusal=%+v", got.Status, got.CompletedEffects, got.Refusal)
	}
}

type recordsTestCheckpointMgr struct {
	hitl.CheckpointManager
	approve atomic.Bool
	expire  atomic.Bool
	cards   atomic.Int32
	lastSub string
}

func (m *recordsTestCheckpointMgr) checkpointResponse() *hitl.CheckpointResponse {
	if m.approve.Load() {
		return &hitl.CheckpointResponse{
			CheckpointID: "cp-records-1",
			Status:       hitl.DecisionStatusApproved,
			Result:       &hitl.DecisionResult{Approved: true, OptionID: "approve_records_once"},
		}
	}
	if m.expire.Load() {
		return &hitl.CheckpointResponse{CheckpointID: "cp-records-1", Status: hitl.DecisionStatusExpired}
	}
	return &hitl.CheckpointResponse{
		CheckpointID: "cp-records-1",
		Status:       hitl.DecisionStatusRejected,
		Result:       &hitl.DecisionResult{Approved: false},
	}
}

func (m *recordsTestCheckpointMgr) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.cards.Add(1)
	if req.ApprovalPlan != nil {
		var labels []string
		for _, target := range req.ApprovalPlan.Subject.Targets {
			labels = append(labels, target.Label)
		}
		m.lastSub = strings.Join(labels, ",")
	}
	return m.checkpointResponse(), nil
}

func (m *recordsTestCheckpointMgr) PollCheckpoint(context.Context, string) (*hitl.CheckpointResponse, error) {
	return m.checkpointResponse(), nil
}

func (m *recordsTestCheckpointMgr) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (m *recordsTestCheckpointMgr) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}

func TestRecordsRuleGateCommandAndGuestEnforcement(t *testing.T) {
	f, _, frame, _ := recordsFixture(t, []string{"root"})
	profile := sandbox.ToolProfile{
		ID:             "fixture",
		Tools:          map[string]bool{"command": true, "python": true},
		CommandEffects: toolcontract.AllCommandEffects(),
		Records:        recordrelations.Kinds(),
	}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
	defer f.Boundary.SetProfileSource(nil)

	rulesPath := filepath.Join(t.TempDir(), "approvals.yaml")
	rulesYAML := "rules:\n  - category: records\n    pattern: sandbox\n    effect: deny\n  - category: records\n    pattern: review\n    effect: ask\n  - category: records\n    pattern: coordination\n    effect: ask\n"
	testutil.FailErr(t, "write approvals.yaml", os.WriteFile(rulesPath, []byte(rulesYAML), 0o600))
	store, err := settings.NewApprovalStoreAt(rulesPath)
	testutil.FailErr(t, "approval store", err)
	defer store.Close()
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())

	readers := &recordrelations.Readers{
		ReviewRuns: func(context.Context, recordrelations.Request) ([]recordrelations.ReviewRunsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ReviewRunsRow{{RunId: "r1", Phase: "review"}}, nil, nil
		},
		Workers: func(context.Context, recordrelations.Request) ([]recordrelations.WorkersRow, []recordrelations.Incomplete, error) {
			return []recordrelations.WorkersRow{{WorkerId: "w1", Name: "alpha", Role: "worker", State: "working"}}, nil, nil
		},
	}

	origConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		origConfigure(tc)
		tc.Host.Databases = frame
		tc.Host.RecordReaders = readers
		tc.Host.RecordsApprovalGate = gate
		tc.Host.ChildWorkerSessions = map[string]string{"w1": ""}
		// The guest calls below enter at the runner, past the executor that binds this.
		tc.Host.RecordsAskDecision = &recordrelations.AskDecision{}
		call := *tc
		tc.Host.RecordsAdmitAsk = func(ctx context.Context, kinds []recordrelations.Kind, rels []recordrelations.Name) error {
			return f.Runtime.Executor.Approvals.ApproveRecordsKinds(ctx, call, kinds, rels)
		}
	}

	// Command route: sandbox denied by RuleApprovalGate.
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM processes'`); got.Status == 0 || got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsNotAvailable.String() {
		t.Fatalf("sandbox deny in command: status=%d refusal=%+v", got.Status, got.Refusal)
	}
	// Command route: review ask fails closed when CheckpointManager is unwired.
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM review_runs'`); got.Status == 0 || got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsNotAvailable.String() {
		t.Fatalf("review ask with unwired checkpoint manager: status=%d refusal=%+v", got.Status, got.Refusal)
	}
	// Wire real production CheckpointManager review path onto Executor.Approvals.
	cpMgr := &recordsTestCheckpointMgr{}
	f.Runtime.Executor.Approvals.SetCheckpointManager(t.Context(), cpMgr, gate)

	// Ordinary non-ask read produces zero checkpoint cards.
	beforeOrdinary := cpMgr.cards.Load()
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT 1'`); got.Status != 0 || cpMgr.cards.Load() != beforeOrdinary {
		t.Fatalf("ordinary read prompted or failed: status=%d cards=%d (want %d) refusal=%+v", got.Status, cpMgr.cards.Load(), beforeOrdinary, got.Refusal)
	}
	// Unreachable demand after .quit, invalid dot commands, malformed metadata, or past MaxStatements
	// produces zero checkpoint cards through the real command route.
	if got := callComposedProgram(t, f, "sqlite3 \"$db/records.db\" '.quit\nSELECT COUNT(*) FROM review_runs'"); got.Status != 0 || cpMgr.cards.Load() != beforeOrdinary {
		t.Fatalf("unreachable after .quit prompted or failed: status=%d cards=%d (want %d) refusal=%+v", got.Status, cpMgr.cards.Load(), beforeOrdinary, got.Refusal)
	}
	if got := callComposedProgram(t, f, "sqlite3 \"$db/records.db\" '.headers invalid\nSELECT COUNT(*) FROM review_runs'"); got.Status == 0 || cpMgr.cards.Load() != beforeOrdinary {
		t.Fatalf("invalid dot command before ask prompted or succeeded: status=%d cards=%d (want %d) refusal=%+v", got.Status, cpMgr.cards.Load(), beforeOrdinary, got.Refusal)
	}
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT name FROM sqlite_schema JOIN review_runs; SELECT COUNT(*) FROM workers'`); got.Status == 0 || cpMgr.cards.Load() != beforeOrdinary {
		t.Fatalf("malformed metadata before ask prompted or succeeded: status=%d cards=%d (want %d) refusal=%+v", got.Status, cpMgr.cards.Load(), beforeOrdinary, got.Refusal)
	}
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'DETACH main; SELECT COUNT(*) FROM review_runs'`); got.Status == 0 || cpMgr.cards.Load() != beforeOrdinary {
		t.Fatalf("reserved alias DETACH main before ask prompted or succeeded: status=%d cards=%d (want %d) refusal=%+v", got.Status, cpMgr.cards.Load(), beforeOrdinary, got.Refusal)
	}
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" "ATTACH 'peer.db'; SELECT COUNT(*) FROM review_runs"`); got.Status == 0 || cpMgr.cards.Load() != beforeOrdinary {
		t.Fatalf("malformed ATTACH before ask prompted or succeeded: status=%d cards=%d (want %d) refusal=%+v", got.Status, cpMgr.cards.Load(), beforeOrdinary, got.Refusal)
	}
	overLimitSQL := strings.Repeat("SELECT 1;", shell.MaxStatements) + "SELECT COUNT(*) FROM review_runs;"
	if got := callComposedProgram(t, f, fmt.Sprintf("sqlite3 \"$db/records.db\" '%s'", overLimitSQL)); got.Status == 0 || cpMgr.cards.Load() != beforeOrdinary {
		t.Fatalf("statement 129 ask prompted or succeeded: status=%d cards=%d (want %d) refusal=%+v", got.Status, cpMgr.cards.Load(), beforeOrdinary, got.Refusal)
	}

	// Sequential SQL statements in one command call combine demand into ONE card (denied, then approved).
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM review_runs; SELECT COUNT(*) FROM workers'`); got.Status == 0 || got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsNotAvailable.String() {
		t.Fatalf("sequential ask denied in command: status=%d refusal=%+v", got.Status, got.Refusal)
	}
	if cpMgr.cards.Load() != 1 || cpMgr.lastSub != "coordination,review" {
		t.Fatalf("sequential denied cards=%d subject=%q, want 1 and coordination,review", cpMgr.cards.Load(), cpMgr.lastSub)
	}

	// Sequential SQL statements approved: ONE card covering both kinds, clears authority gate.
	cpMgr.approve.Store(true)
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM review_runs; SELECT COUNT(*) FROM workers'`); cpMgr.cards.Load() != 2 || cpMgr.lastSub != "coordination,review" || (got.Refusal != nil && got.Refusal.Code == policycode.CommandRecordsNotAvailable.String()) {
		t.Fatalf("sequential ask approved in command: cards=%d subject=%q refusal=%+v", cpMgr.cards.Load(), cpMgr.lastSub, got.Refusal)
	}
	// Approval must NOT persist into the next invocation: a fresh call re-evaluates and denies.
	cpMgr.approve.Store(false)
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM review_runs'`); got.Status == 0 || got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsNotAvailable.String() || got.Refusal.Details["records_approval_denied"] != true || cpMgr.cards.Load() != 3 {
		t.Fatalf("next invocation must not inherit prior call approval: status=%d cards=%d refusal=%+v", got.Status, cpMgr.cards.Load(), got.Refusal)
	}
	// A request that expires is no decision, and the refusal says so.
	cpMgr.expire.Store(true)
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM review_runs'`); got.Refusal == nil || got.Refusal.Details["records_approval_unanswered"] != true {
		t.Fatalf("expired request: refusal=%+v", got.Refusal)
	}
	cpMgr.expire.Store(false)

	// Revoking session kind in profile immediately withholds observations.
	profile.Records = []recordrelations.Kind{recordrelations.RootKind}
	if got := callComposedProgram(t, f, `sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM observations'`); got.Status == 0 || got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsNotAvailable.String() {
		t.Fatalf("revoked session kind in command: status=%d refusal=%+v", got.Status, got.Refusal)
	}
	profile.Records = recordrelations.Kinds()

	// Guest Python route: RuleApprovalGate sandbox deny and strict one-decision-per-call ask enforcement.
	t.Run("python guest", func(t *testing.T) {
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

		guestDeny := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as con:
    con.execute("SELECT COUNT(*) FROM processes").fetchone()
`
		raw, err := f.Invoke(t, guestCtx, "python", map[string]any{"code": guestDeny}, runner.Run)
		testutil.FailErr(t, "invoke python guest deny", err)
		var pyOut portablepython.ToolResponse
		testutil.FailErr(t, "decode python guest deny", json.Unmarshal([]byte(raw), &pyOut))
		if pyOut.ExitCode == 0 || pyOut.Workspace.Requests == 0 {
			t.Fatalf("sandbox deny in python guest did not fail via records broker: %s", raw)
		}

		// Dynamic guest call 1: denied first ask caught in try/except, then second ask kind refuses WITHOUT re-prompting.
		cpMgr.approve.Store(false)
		beforeGuestDenied := cpMgr.cards.Load()
		guestCaughtDeny := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as con:
    try:
        con.execute("SELECT COUNT(*) FROM review_runs").fetchone()
        raise AssertionError("review_runs unexpectedly succeeded")
    except sqlite3.Error:
        pass
    con.execute("SELECT COUNT(*) FROM workers").fetchone()
`
		rawDeny, err := f.Invoke(t, guestCtx, "python", map[string]any{"code": guestCaughtDeny}, runner.Run)
		testutil.FailErr(t, "invoke python guest caught deny", err)
		var pyDenyOut portablepython.ToolResponse
		testutil.FailErr(t, "decode python guest caught deny", json.Unmarshal([]byte(rawDeny), &pyDenyOut))
		if pyDenyOut.ExitCode == 0 || cpMgr.cards.Load() != beforeGuestDenied+1 {
			t.Fatalf("caught deny follow-up in python guest: exit=%d cards=%d (want %d) raw=%s", pyDenyOut.ExitCode, cpMgr.cards.Load(), beforeGuestDenied+1, rawDeny)
		}

		// Guest call 2: a kind not yet named asks once more in Python as well;
		// repeating an already-approved kind does not re-prompt.
		cpMgr.approve.Store(true)
		beforeGuestApproved := cpMgr.cards.Load()
		guestApproveThenUnreviewed := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as con:
    con.execute("SELECT COUNT(*) FROM review_runs").fetchone()
    con.execute("SELECT COUNT(*) FROM review_runs").fetchone()
    con.execute("SELECT COUNT(*) FROM workers").fetchone()
`
		rawApp, err := f.Invoke(t, guestCtx, "python", map[string]any{"code": guestApproveThenUnreviewed}, runner.Run)
		testutil.FailErr(t, "invoke python guest approved then unreviewed", err)
		var pyAppOut portablepython.ToolResponse
		testutil.FailErr(t, "decode python guest approved then unreviewed", json.Unmarshal([]byte(rawApp), &pyAppOut))
		if pyAppOut.ExitCode != 0 || cpMgr.cards.Load() != beforeGuestApproved+2 || cpMgr.lastSub != "coordination" {
			t.Fatalf("approved then new kind in python guest: exit=%d cards=%d (want %d) subject=%q raw=%s", pyAppOut.ExitCode, cpMgr.cards.Load(), beforeGuestApproved+2, cpMgr.lastSub, rawApp)
		}
	})
}

// TestRecordsOneDecisionPerCommandMatrix checks that record-read approvals belong
// to the tool call across sequential sqlite3 programs and Python programs:
// same kind vs new kind, approved vs denied, and rules tightened to deny between
// programs, counting both approval cards and reader calls.
func TestRecordsOneDecisionPerCommandMatrix(t *testing.T) {
	f, _, frame, _ := recordsFixture(t, []string{"root"})
	profile := sandbox.ToolProfile{
		ID:             "fixture",
		Tools:          map[string]bool{"command": true, "python": true},
		CommandEffects: toolcontract.AllCommandEffects(),
		Records:        recordrelations.Kinds(),
	}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
	defer f.Boundary.SetProfileSource(nil)

	rulesPath := filepath.Join(t.TempDir(), "approvals.yaml")
	testutil.FailErr(t, "write approvals.yaml", os.WriteFile(rulesPath, []byte("rules: []\n"), 0o600))
	store, err := settings.NewApprovalStoreAt(rulesPath)
	testutil.FailErr(t, "approval store", err)
	defer store.Close()
	setRules := func(reviewEffect, coordEffect settings.ApprovalEffect) {
		t.Helper()
		testutil.FailErr(t, "put global rules", store.PutGlobal(settings.ApprovalConfig{
			Rules: []settings.ApprovalRule{
				{Category: settings.ApprovalCategoryRecords, Pattern: "review", Effect: reviewEffect},
				{Category: settings.ApprovalCategoryRecords, Pattern: "coordination", Effect: coordEffect},
			},
		}))
	}
	setRules(settings.ApprovalEffectAsk, settings.ApprovalEffectAsk)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())

	cpMgr := &recordsTestCheckpointMgr{}
	f.Runtime.Executor.Approvals.SetCheckpointManager(t.Context(), cpMgr, gate)

	var reviewReads, coordReads atomic.Int64
	var tightenAfterFirstRead atomic.Bool
	readers := &recordrelations.Readers{
		ReviewRuns: func(context.Context, recordrelations.Request) ([]recordrelations.ReviewRunsRow, []recordrelations.Incomplete, error) {
			reviewReads.Add(1)
			if tightenAfterFirstRead.Swap(false) {
				setRules(settings.ApprovalEffectDeny, settings.ApprovalEffectAsk)
			}
			return []recordrelations.ReviewRunsRow{{RunId: "r1", Phase: "review"}}, nil, nil
		},
		Workers: func(context.Context, recordrelations.Request) ([]recordrelations.WorkersRow, []recordrelations.Incomplete, error) {
			coordReads.Add(1)
			return []recordrelations.WorkersRow{{WorkerId: "w1", Name: "alpha", Role: "worker", State: "working"}}, nil, nil
		},
	}

	origConfigure := f.Configure
	var bindGuestAskDecision atomic.Bool
	f.Configure = func(tc *tools.ToolContext) {
		origConfigure(tc)
		tc.Host.Databases = frame
		tc.Host.RecordReaders = readers
		tc.Host.RecordsApprovalGate = gate
		tc.Host.ChildWorkerSessions = map[string]string{"w1": ""}
		if bindGuestAskDecision.Load() {
			tc.Host.RecordsAskDecision = &recordrelations.AskDecision{}
		}
		call := *tc
		tc.Host.RecordsAdmitAsk = func(ctx context.Context, kinds []recordrelations.Kind, rels []recordrelations.Name) error {
			return f.Runtime.Executor.Approvals.ApproveRecordsKinds(ctx, call, kinds, rels)
		}
	}

	type matrixCase struct {
		name        string
		secondRel   string // "review_runs" (same kind) or "workers" (new kind)
		approve     bool
		tighten     bool
		wantRefused bool
		wantCards   int32
		wantRev     int64
		wantCoord   int64
	}
	cases := []matrixCase{
		{name: "same_kind_yes", secondRel: "review_runs", approve: true, wantRefused: false, wantCards: 1, wantRev: 2, wantCoord: 0},
		{name: "same_kind_no", secondRel: "review_runs", approve: false, wantRefused: true, wantCards: 1, wantRev: 0, wantCoord: 0},
		{name: "new_kind_yes", secondRel: "workers", approve: true, wantRefused: false, wantCards: 2, wantRev: 1, wantCoord: 1},
		{name: "new_kind_no", secondRel: "workers", approve: false, wantRefused: true, wantCards: 1, wantRev: 0, wantCoord: 0},
		{name: "same_kind_yes_tightened_to_deny", secondRel: "review_runs", approve: true, tighten: true, wantRefused: true, wantCards: 1, wantRev: 1, wantCoord: 0},
	}

	for _, tc := range cases {
		t.Run("command/"+tc.name, func(t *testing.T) {
			setRules(settings.ApprovalEffectAsk, settings.ApprovalEffectAsk)
			cpMgr.approve.Store(tc.approve)
			tightenAfterFirstRead.Store(tc.tighten)
			cardsBefore := cpMgr.cards.Load()
			reviewReads.Store(0)
			coordReads.Store(0)

			// Use ";" so both sqlite3 programs attempt to run in sequence.
			program := fmt.Sprintf(`sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM review_runs'; sqlite3 "$db/records.db" 'SELECT COUNT(*) FROM %s'`, tc.secondRel)
			got := callComposedProgram(t, f, program)
			if tc.wantRefused {
				if got.Status == 0 || got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsNotAvailable.String() {
					t.Fatalf("status=%d refusal=%+v, want COMMAND_RECORDS_NOT_AVAILABLE refusal", got.Status, got.Refusal)
				}
			} else if got.Status != 0 || got.Refusal != nil {
				t.Fatalf("status=%d refusal=%+v, want status 0 and no refusal", got.Status, got.Refusal)
			}
			if cards := cpMgr.cards.Load() - cardsBefore; cards != tc.wantCards {
				t.Fatalf("cards=%d, want %d", cards, tc.wantCards)
			}
			if reviewReads.Load() != tc.wantRev || coordReads.Load() != tc.wantCoord {
				t.Fatalf("reads=(review:%d coord:%d), want (review:%d coord:%d)", reviewReads.Load(), coordReads.Load(), tc.wantRev, tc.wantCoord)
			}
		})
	}

	// Python route: two separate connections in one Python call share the call decision.
	t.Run("python", func(t *testing.T) {
		bindGuestAskDecision.Store(true)
		defer bindGuestAskDecision.Store(false)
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

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				setRules(settings.ApprovalEffectAsk, settings.ApprovalEffectAsk)
				cpMgr.approve.Store(tc.approve)
				tightenAfterFirstRead.Store(tc.tighten)
				cardsBefore := cpMgr.cards.Load()
				reviewReads.Store(0)
				coordReads.Store(0)

				code := fmt.Sprintf(`import os, sqlite3
from pathlib import Path
p = Path(os.environ["db"]) / "records.db"
with sqlite3.connect(p) as c1:
    try:
        c1.execute("SELECT COUNT(*) FROM review_runs").fetchone()
    except sqlite3.Error:
        pass
with sqlite3.connect(p) as c2:
    c2.execute("SELECT COUNT(*) FROM %s").fetchone()
`, tc.secondRel)
				raw, err := f.Invoke(t, guestCtx, "python", map[string]any{"code": code}, runner.Run)
				testutil.FailErr(t, "invoke python", err)
				var pyOut portablepython.ToolResponse
				testutil.FailErr(t, "decode python", json.Unmarshal([]byte(raw), &pyOut))
				wantZero := !tc.wantRefused
				if (pyOut.ExitCode == 0) != wantZero {
					t.Fatalf("python exit=%d wantZero=%t raw=%s", pyOut.ExitCode, wantZero, raw)
				}
				if cards := cpMgr.cards.Load() - cardsBefore; cards != tc.wantCards {
					t.Fatalf("cards=%d, want %d", cards, tc.wantCards)
				}
				if reviewReads.Load() != tc.wantRev || coordReads.Load() != tc.wantCoord {
					t.Fatalf("reads=(review:%d coord:%d), want (review:%d coord:%d)", reviewReads.Load(), coordReads.Load(), tc.wantRev, tc.wantCoord)
				}
			})
		}
	})
}
