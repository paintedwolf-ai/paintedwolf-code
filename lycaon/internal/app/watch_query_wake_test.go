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
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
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
		var result struct {
			Stdout string `json:"stdout"`
		}
		testutil.FailErr(t, "decode "+raw, json.Unmarshal([]byte(raw), &result))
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
		"root":     `subscribe --deliver collect "$db/watched.db" "` + query + `"`,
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

	queried := run(`sqlite3 "$db/watched.db" "` + query + `"`)
	for name, handle := range handles {
		var delivery queryengine.DeliveryEnvelope
		output := run("wait " + handle)
		testutil.FailErr(t, "decode delivery "+output, json.Unmarshal([]byte(output), &delivery))
		if !delivery.Complete || len(delivery.Rows) != 1 || len(delivery.Rows[0].Values) != 2 {
			t.Fatalf("%s delivery = %s", name, output)
		}
		values := delivery.Rows[0].Values
		if got := values[0].Text + "|" + values[1].Text; got != queried || queried != "watched-scan|complete" {
			t.Errorf("%s delivered %q, a query returns %q", name, got, queried)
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
