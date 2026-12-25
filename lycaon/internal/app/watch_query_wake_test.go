package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A scan committed in the built application reaches a subscription on the
// root's own database and one that attaches it, with the rows an ordinary
// query returns.
func TestCommittedScanWakesRootSubscriptions(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	ctx := t.Context()
	app, err := Build(ctx, testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build app", err)
	t.Cleanup(func() { _ = app.Close() })
	runWatchQueries(t, app)

	dir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "root", err)
	testutil.FailErr(t, "seed root", os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o644))
	proj, err := project.NewSQLRegistry(app.DB).Create(ctx, project.CreateParams{Name: "watched", Roots: []project.AttachRootParams{{Path: dir, Label: "watched"}}})
	testutil.FailErr(t, "project", err)
	sess, err := sessionstore.NewSQL(app.DB).Sessions.Create(ctx, wire.CreateSessionRequest{ProjectID: proj.ID, Posture: wire.SessionPostureBuild}, proj.ID)
	testutil.FailErr(t, "session", err)
	tc, err := app.Sessions.Manager.ToolContext.Build(ctx, sess, "coordinator", inject.Machine{})
	testutil.FailErr(t, "tool context", err)
	tc.Turn.TurnSurfaceID = "implement_investigate"
	calls := 0
	run := func(program string) string {
		t.Helper()
		calls++
		callID, args := fmt.Sprintf("call-%d", calls), map[string]any{"command": program}
		contract, ok := toolcontract.Lookup("command")
		if !ok {
			t.Fatal("command has no contract")
		}
		receipt, err := app.Sessions.Invocations.Begin(ctx, invocation.Start{
			ProjectID: proj.ID, SessionID: sess.ID, ToolCallID: callID, ToolName: "command", Args: args, Contract: contract,
		})
		testutil.FailErr(t, "begin "+program, err)
		tc.Identity.ToolCallID = callID
		tc.Invocation = tools.Invocation{
			ID: receipt.ID, ProjectID: proj.ID, SessionID: sess.ID, ToolCallID: callID, ToolName: "command",
			ArgsDigest: receipt.ArgsDigest, ContractDigest: contract.Digest(), Contract: contract,
		}
		raw, err := app.ToolRegistry.Run(ctx, "command", args, tc)
		testutil.FailErr(t, program, err)
		t.Logf("%s: %s", program, raw)
		var result struct {
			Status int    `json:"status"`
			Stdout string `json:"stdout"`
		}
		testutil.FailErr(t, "decode "+raw, json.Unmarshal([]byte(raw), &result))
		if result.Status != 0 {
			t.Fatalf("%s ended with status %d", program, result.Status)
		}
		return strings.TrimSpace(result.Stdout)
	}

	scans := scan.NewSQLStore(app.DB)
	testutil.FailErr(t, "request scan", scans.Runs.Insert(ctx, wire.CodeScan{
		ID: "watched-scan", SessionID: sess.ID, CanonicalPath: dir, ScannerID: "lycaon-sast",
		Categories: []wire.ScanCategory{wire.ScanCategorySecurity}, Status: wire.CodeScanStatusPending,
		CreatedAt: time.Now().UTC(), Trigger: wire.ScanTriggerManual,
	}, nil, ""))

	const query = `SELECT scan_id, state FROM scan_runs WHERE state = 'complete'`
	attached := strings.Replace(query, "scan_runs", "watched.scan_runs", 1)
	handles := map[string]string{}
	for name, program := range map[string]string{
		"root":     `subscribe --deliver wake "$db/watched.db" "` + query + `"`,
		"attached": `subscribe --deliver collect --attach watched="$db/watched.db" "$db/records.db" "` + attached + `"`,
	} {
		handles[name], _, _ = strings.Cut(run(program), "\n")
	}
	if before := run(`sqlite3 "$db/watched.db" "` + query + `"`); before != "" {
		t.Fatalf("rows before the scan completed: %q", before)
	}

	claimed, err := scans.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim scan", err)
	won, err := scans.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{})
	testutil.FailErr(t, "complete scan", err)
	if !won {
		t.Fatal("scan completion lost its claim")
	}

	requireOneWakeTold(t, app, sess.ID, handles)
	queried := run(`sqlite3 "$db/watched.db" "` + query + `"`)
	for name, handle := range handles {
		var delivery struct {
			Complete bool       `json:"complete"`
			Rows     [][]string `json:"rows"`
		}
		output := run("wait " + handle)
		testutil.FailErr(t, "decode delivery "+output, json.Unmarshal([]byte(output), &delivery))
		if !delivery.Complete || len(delivery.Rows) != 1 || len(delivery.Rows[0]) != 2 {
			t.Fatalf("%s delivery = %s", name, output)
		}
		if got := strings.Join(delivery.Rows[0], "|"); got != queried || queried != "watched-scan|complete" {
			t.Errorf("%s delivered %q, a query returns %q", name, got, queried)
		}
	}
}

// requireOneWakeTold waits until both subscriptions fired. The session, which
// runs no workflow, gets one turn from its watches, and the turn's opening tells
// of both fires once.
func requireOneWakeTold(t *testing.T, app *ServeApp, sessionID string, handles map[string]string) {
	t.Helper()
	ctx, coordinator := t.Context(), app.Sessions.Manager.Coordinator
	testutil.WaitFor(t, "both subscriptions fire", func() bool {
		owed, err := coordinator.Owed.List(ctx, sessionID)
		testutil.FailErr(t, "list owed results", err)
		// The session is owed the scan itself too.
		owed = slices.DeleteFunc(owed, func(result loopwake.OwedResult) bool { return result.Wake != anchor.WatchFired })
		return len(owed) == len(handles)
	})
	loop := coordinator.Runtime.CoordinatorLoop()
	watches, gate := loop.Waits.Subscriptions.WatchStore(), ambientWakeGate(app.Sessions.Manager, loop, queryengine.NewSQLDeliveryArbiter(app.DB, nil, nil).OwesTurn)
	// The turn ends with its opening, before the model is asked.
	gate.DispatchTurn = func(ctx context.Context, sessionID, _, _ string, admission *sessionstore.SubmissionAdmission) error {
		if !admission.Eligible(ctx) {
			return errors.New("the wake is not admitted")
		}
		tx, err := app.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err := admission.BeforeCommit(ctx, tx); err != nil {
			return err
		}
		if err := errors.Join(tx.Commit(), admission.AfterCommit()); err != nil {
			return err
		}
		return coordinator.Guidance.DeliverPending(ctx, sessionID, nil)
	}
	watches.SetAmbientWakeGate(gate)
	for _, want := range []bool{true, false} {
		woke, err := watches.TriggerAmbientWake(ctx, sessionID)
		testutil.FailErr(t, "wake", err)
		if woke != want {
			t.Fatalf("woke = %t, want %t", woke, want)
		}
	}
	messages, err := sessionstore.NewSQL(app.DB).Transcript.GetMessages(ctx, sessionID)
	testutil.FailErr(t, "read transcript", err)
	for name, handle := range handles {
		told := 0
		for _, message := range messages {
			if message.HostSignalID == "watch.fired" && strings.Contains(message.Content, handle) {
				told++
			}
		}
		if told != 1 {
			t.Errorf("%s was told %d times", name, told)
		}
	}
}

// runWatchQueries runs only the query engine's runner, so the test decides when
// a scan completes.
func runWatchQueries(t *testing.T, app *ServeApp) {
	t.Helper()
	i := slices.IndexFunc(app.runners.runners, func(r backgroundRunner) bool { return r.name == "watch-queries" })
	if i < 0 {
		t.Fatal("query engine runner is not registered")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- app.runners.runners[i].run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("query engine runner: %v", err)
		}
	})
}
