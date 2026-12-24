package toolhost

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/browserengine/browsertest"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/page"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFailedCheckerSupersededByBrowserForSameGameAndSource(t *testing.T) {
	browsertest.SkipIfNoBrowser(t)
	f := newComposedProgramFixture(t)
	ctx := t.Context()
	testutil.FailErr(t, "write game", os.WriteFile(filepath.Join(f.Dir, "index.html"), []byte(`<button id="move" onclick="document.querySelector('#result').textContent='Won'">Move</button><p id="result">Playing</p>`), 0600))
	ledger := f.AttachLedger(t, sourceledger.Timing{})
	tx := store.NewSQL(f.Database).Transcript
	testutil.FailErr(t, "record turn", tx.AppendMessages(ctx, f.Session, api.Message{ID: "intent", Role: api.MessageRoleUser, Content: "Verify game"}, api.Message{ID: "assistant", Role: api.MessageRoleAssistant, Content: "Run checker"}))
	previous := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		previous(tc)
		tc.Effects.Out = &tools.ToolInvocationOut{}
		tc.Turn.UserIntentID = "intent"
		_, err := f.Database.ExecContext(ctx, "UPDATE invocation_receipts SET assistant_message_id='assistant' WHERE id=? AND session_id=?", tc.Invocation.ID, f.Session)
		testutil.FailErr(t, "bind fixture invocation to assistant", err)
	}
	pool := browser.NewPool("")
	pool.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(pool.Close)
	pages := pagesession.NewRegistry(pagesession.DefaultConfig())
	t.Cleanup(func() { pages.Close(ctx) })
	initial, err := f.Invoke(t, ctx, "page_open", map[string]any{"project_dir": f.Dir, "bind_source": true}, page.OpenHandler(pool, pages, nil, nil))
	testutil.FailErr(t, "open exact source", err)
	var opened page.OpenResult
	testutil.FailErr(t, "parse page", json.Unmarshal([]byte(initial), &opened))
	if opened.SourceArtifact == nil {
		v, r := sourceledger.VerificationState(ctx, ledger.Inventory, f.Dir)
		t.Fatalf("no exact source: %q %q, %s", v, r, initial)
	}
	goBinary, err := exec.LookPath("go")
	testutil.FailErr(t, "locate checker", err)
	cmd := argv.JoinCommandLine(nil, "external", []string{"--", goBinary, "test", filepath.Join(f.ScratchDir, "game.py")})
	spec := progress.ObjectiveSpec{Artifact: *opened.SourceArtifact, Predicate: progress.VerificationPredicate{Kind: "transition", ActionSelector: "#move", Selector: "#result", Expected: "Won", Checker: cmd}}
	plans := f.ProgressStore()
	added, err := plans.Apply(ctx, f.Session, progress.Mutation{Add: []progress.AddRowSpec{{Label: "Check game state", Objective: &spec}}}, progress.ApplyOptions{TurnID: "intent"})
	testutil.FailErr(t, "create objective", err)
	id := added.AddedItemIDs[0]
	root := func(context.Context, string) string { return f.Session }
	f.Runtime.ProgressStore, f.Runtime.RootSession = plans, root
	receipts := f.Recorder.VerificationReceipts()
	checker := native.VerifyTool{Progress: plans, RootSession: root, Programs: f.Runtime, Inputs: native.ExecutionRevisions{Boundary: f.Boundary}, ChildReceipt: receipts.ReadChild, MatchingChild: receipts.MatchingChild}
	// Settlement certifies only the exact checker, so the fixture writes its input beforehand.
	testutil.FailErr(t, "write checker input", os.WriteFile(filepath.Join(f.ScratchDir, "game.py"), []byte("test"), 0o600))
	raw, err := f.Invoke(t, ctx, "verify", map[string]any{"command": cmd, "objective_id": id}, checker.Run)
	testutil.FailErr(t, "run failed checker", err)
	state, err := plans.Snapshot(ctx, f.Session)
	testutil.FailErr(t, "read failed verifier", err)
	row := state.Rows[len(state.Rows)-1]
	if row.Verification.Decision.Status != "failed" || row.Verification.Decision.Reason != "checker_failed" {
		t.Fatalf("failed verifier: %+v; %s", row.Verification, raw)
	}
	_, err = f.Invoke(t, ctx, "page_act", map[string]any{"id": opened.ID, "objective_id": id, "actions": []any{map[string]any{"type": "click", "selector": "#move"}}}, page.ActHandler(pages, nil, plans))
	testutil.FailErr(t, "drive same source", err)
	reopened, err := progress.NewSQLStore(f.Database).Snapshot(ctx, f.Session)
	testutil.FailErr(t, "reload", err)
	r := reopened.Rows[len(reopened.Rows)-1].Verification
	if len(r.History) != 2 || r.History[0].Decision.Status != "failed" || r.Decision.Status != "verified" {
		t.Fatalf("reloaded: %+v", r)
	}
}

func TestVerifyReportsExecutedGoSuiteOnCurrentSource(t *testing.T) {
	ctx := t.Context()
	f := newComposedProgramFixture(t)
	// Keep the foreground park clock deterministic under cold-GOCACHE CI load
	// so the single suite execution settles inline without parking mid-compile.
	f.Runtime.Clock = programtest.NewManualClock()
	for name, contents := range map[string]string{"go.mod": "module example.test/game\n\ngo 1.22\n", "game_test.go": "package game\nimport \"testing\"\nfunc TestMove(t *testing.T){}\n"} {
		testutil.FailErr(t, "seed Go suite", os.WriteFile(filepath.Join(f.Dir, name), []byte(contents), 0600))
	}
	ledger := f.AttachLedger(t, sourceledger.Timing{})
	tx := store.NewSQL(f.Database).Transcript
	testutil.FailErr(t, "record turn", tx.AppendMessages(ctx, f.Session, api.Message{ID: "intent", Role: api.MessageRoleUser, Content: "Check suite"}, api.Message{ID: "assistant", Role: api.MessageRoleAssistant, Content: "Run tests"}))
	previous := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		previous(tc)
		tc.Effects.Out = &tools.ToolInvocationOut{}
		tc.Turn.UserIntentID = "intent"
		// Keep the real compiler's writes in the already-admitted session scratch.
		tc.Host.HostResourceEnv = append(tc.Host.HostResourceEnv, "GOCACHE="+filepath.Join(f.ScratchDir, "go-build"))
		_, err := f.Database.ExecContext(ctx, "UPDATE invocation_receipts SET assistant_message_id='assistant' WHERE id=? AND session_id=?", tc.Invocation.ID, f.Session)
		testutil.FailErr(t, "bind fixture invocation", err)
	}
	version, identity := sourceledger.VerificationState(ctx, ledger.Inventory, f.Dir)
	binary, err := exec.LookPath("go")
	testutil.FailErr(t, "locate Go test runner", err)
	cmd := argv.JoinCommandLine(nil, "external", []string{"--", binary, "test", "-json", "-count=1", "."})
	plans := f.ProgressStore()
	added, err := plans.Apply(ctx, f.Session, progress.Mutation{Add: []progress.AddRowSpec{{Label: "Check suite", Objective: &progress.ObjectiveSpec{Artifact: progress.VerificationArtifact{Kind: "source_tree", Version: version, Identity: identity}, Predicate: progress.VerificationPredicate{Kind: "suite", Selector: "example.test/game::TestMove", Expected: "pass", Checker: cmd}}}}}, progress.ApplyOptions{TurnID: "intent"})
	testutil.FailErr(t, "adopt suite", err)
	root := func(context.Context, string) string { return f.Session }
	f.Runtime.ProgressStore, f.Runtime.RootSession = plans, root
	receipts := f.Recorder.VerificationReceipts()
	check := native.VerifyTool{Progress: plans, RootSession: root, Programs: f.Runtime, ChildReceipt: receipts.ReadChild, MatchingChild: receipts.MatchingChild}
	out, err := f.Invoke(t, ctx, "verify", map[string]any{"objective_id": added.AddedItemIDs[0], "command": cmd}, check.Run)
	testutil.FailErr(t, "run suite", err)
	var record progress.VerificationRecord
	testutil.FailErr(t, "decode suite decision", json.NewDecoder(strings.NewReader(out)).Decode(&record))
	if record.Decision.Status != "verified" || len(record.History) != 1 || record.History[0].Observation.Count != 1 {
		t.Fatalf("suite outcome: %s", out)
	}
}
