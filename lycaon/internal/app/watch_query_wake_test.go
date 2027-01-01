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
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/pathnotice"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// watchApp is the built application with one project and one session that runs
// command programs. dir is the project's first root.
type watchApp struct {
	*ServeApp
	dir     string
	session *wire.Session
	context tools.ToolContext
	calls   int
	restart func()
}

func newWatchApp(t *testing.T) *watchApp { return newWatchAppWithRoots(t, "watched") }

// newWatchAppWithRoots gives the project one root for each label. A root's
// database is named after its label.
func newWatchAppWithRoots(t *testing.T, labels ...string) *watchApp {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	// Programs start in the sandbox, as they do in the served host. Without it
	// each process asks for approval.
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "0")
	ctx := t.Context()
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	app, err := Build(ctx, cfg)
	testutil.FailErr(t, "build app", err)
	t.Cleanup(func() { _ = app.Close() })
	stop := runWatchQueries(t, app)

	roots := make([]project.AttachRootParams, len(labels))
	for i, label := range labels {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "root", err)
		testutil.FailErr(t, "seed root", os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o644))
		roots[i] = project.AttachRootParams{Path: dir, Label: label}
	}
	proj, err := project.NewSQLRegistry(app.DB).Create(ctx, project.CreateParams{Name: "watched", Roots: roots})
	testutil.FailErr(t, "project", err)
	sess, err := sessionstore.NewSQL(app.DB).Sessions.Create(ctx, wire.CreateSessionRequest{ProjectID: proj.ID, Posture: wire.SessionPostureBuild}, proj.ID)
	testutil.FailErr(t, "session", err)
	tc, err := app.Sessions.Manager.ToolContext.Build(ctx, sess, "coordinator", inject.Machine{})
	testutil.FailErr(t, "tool context", err)
	tc.Turn.TurnSurfaceID = "implement_investigate"
	a := &watchApp{ServeApp: app, dir: roots[0].Path, session: sess, context: tc}
	a.restart = func() {
		stop()
		testutil.FailErr(t, "close host", app.Close())
		app, err = Build(ctx, cfg)
		testutil.FailErr(t, "restart host", err)
		i := slices.IndexFunc(app.runners.runners, func(r backgroundRunner) bool { return r.name == "boot-recovery" })
		testutil.FailErr(t, "restore the watches", app.runners.runners[i].run(ctx))
		a.ServeApp = app
		stop = runWatchQueries(t, app)
		a.context, err = app.Sessions.Manager.ToolContext.Build(ctx, sess, "coordinator", inject.Machine{})
		testutil.FailErr(t, "restore tool context", err)
		a.context.Turn.TurnSurfaceID = "implement_investigate"
	}
	return a
}

// run executes one command program that succeeds and returns its standard output.
func (a *watchApp) run(t *testing.T, program string) string {
	t.Helper()
	status, stdout, raw := a.execute(t, program)
	if status != 0 {
		t.Fatalf("%s: %s", program, raw)
	}
	return stdout
}

func (a *watchApp) execute(t *testing.T, program string) (status int, stdout, raw string) {
	t.Helper()
	raw = a.call(t, "command", program, map[string]any{"command": program})
	var result struct {
		Status int    `json:"status"`
		Stdout string `json:"stdout"`
	}
	testutil.FailErr(t, "decode "+raw, json.Unmarshal([]byte(raw), &result))
	return result.Status, strings.TrimSpace(result.Stdout), raw
}

// python runs code with the built-in Python, which knows the chat's databases.
func (a *watchApp) python(t *testing.T, code string) {
	t.Helper()
	raw := a.call(t, "python", code, map[string]any{"code": code})
	var result portablepython.ToolResponse
	testutil.FailErr(t, "decode "+raw, json.Unmarshal([]byte(raw), &result))
	if !result.CleanCompletion {
		t.Fatalf("%s: %s", code, raw)
	}
}

func (a *watchApp) call(t *testing.T, tool, program string, args map[string]any) string {
	t.Helper()
	a.calls++
	callID := fmt.Sprintf("call-%d", a.calls)
	contract, ok := toolcontract.Lookup(tool)
	if !ok {
		t.Fatalf("%s has no contract", tool)
	}
	receipt, err := a.Sessions.Invocations.Begin(t.Context(), invocation.Start{
		ProjectID: a.session.ProjectID, SessionID: a.session.ID, ToolCallID: callID, ToolName: tool, Args: args, Contract: contract,
	})
	testutil.FailErr(t, "begin "+program, err)
	tc := a.context
	tc.Identity.ToolCallID = callID
	tc.Invocation = tools.Invocation{
		ID: receipt.ID, ProjectID: a.session.ProjectID, SessionID: a.session.ID, ToolCallID: callID, ToolName: tool,
		ArgsDigest: receipt.ArgsDigest, ContractDigest: contract.Digest(), Contract: contract,
	}
	return a.answerWithoutQuestion(t, program, func(ctx context.Context) (string, error) {
		if tool == "python" {
			// Python is given the databases only on a request that can use them in a command.
			table := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true, "write": true}})
			ctx = toolreach.WithRequest(ctx, promptstest.StockToolReach(t, "command", "python").WithProgramTable(table))
		}
		return a.ToolRegistry.Run(ctx, tool, args, tc)
	})
}

// answerWithoutQuestion returns what a program answers. Nobody approves
// anything in these tests, so a program that asks fails its test and names
// the question.
func (a *watchApp) answerWithoutQuestion(t *testing.T, program string, run func(context.Context) (string, error)) string {
	t.Helper()
	stream, unsubscribe, err := a.Events.Subscribe(t.Context(), events.Subscription{Project: a.session.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "follow the questions of "+program, err)
	defer unsubscribe()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type answer struct {
		raw string
		err error
	}
	done := make(chan answer, 1)
	go func() {
		raw, err := run(ctx)
		done <- answer{raw, err}
	}()
	for {
		select {
		case got := <-done:
			testutil.FailErr(t, program, got.err)
			return got.raw
		case event, open := <-stream:
			if !open {
				stream = nil
				continue
			}
			if event.Topic != wire.EventTopicCheckpoint {
				continue
			}
			question, err := json.Marshal(event.Data)
			testutil.FailErr(t, "encode checkpoint", err)
			var checkpoint wire.CheckpointEvent
			testutil.FailErr(t, "decode checkpoint", json.Unmarshal(question, &checkpoint))
			if checkpoint.SessionID == a.session.ID && checkpoint.Status == wire.CheckpointStatusPending {
				cancel()
				<-done
				t.Fatalf("%s asks for approval: %s", program, question)
			}
		}
	}
}

func (a *watchApp) subscribe(t *testing.T, arguments string) string {
	t.Helper()
	handle, _, _ := strings.Cut(a.run(t, "subscribe --deliver collect "+arguments), "\n")
	return handle
}

// watchTold is what a wait prints of a fire.
type watchTold struct {
	Reason         queryengine.DeliveryReason `json:"reason"`
	TerminalReason queryengine.TerminalReason `json:"terminal_reason"`
	Complete       bool                       `json:"complete"`
	TotalCount     int                        `json:"total_count"`
	Rows           [][]any                    `json:"rows"`
}

// wait returns what the subscription has to tell. It waits for that before it
// runs the command, which would otherwise leave its program waiting.
func (a *watchApp) wait(t *testing.T, handle string) watchTold {
	t.Helper()
	testutil.WaitFor(t, handle+" has something to tell", func() bool {
		var unread int
		testutil.FailErr(t, "count unread fires", a.DB.QueryRowContext(t.Context(),
			`SELECT count(*) FROM watch_query_deliveries WHERE handle = ?1 AND offered_at IS NOT NULL AND shown_at IS NULL`, handle).Scan(&unread))
		return unread > 0
	})
	status, output, raw := a.execute(t, "wait "+handle)
	var told watchTold
	testutil.FailErr(t, "decode "+raw, json.Unmarshal([]byte(output), &told))
	if ended := told.Reason == queryengine.DeliveryTerminal; ended != (status == 1) || !ended && status != 0 {
		t.Fatalf("a wait returned %s", raw)
	}
	return told
}

// A subscription on the session's own tables, directly or through a view,
// wakes on the commit that satisfies it and returns what a query returns.
func TestSavedTableCommitsWakeTheirSubscriptions(t *testing.T) {
	a := newWatchApp(t)
	a.run(t, `sqlite3 "$db/watched.db" "CREATE TABLE tasks(id INTEGER PRIMARY KEY, done INTEGER NOT NULL); INSERT INTO tasks VALUES(1,0),(2,0); CREATE VIEW open_tasks AS SELECT id FROM tasks WHERE done=0; CREATE VIEW open_count AS SELECT count(*) AS n FROM open_tasks"`)
	handles := map[string]string{}
	for name, arguments := range map[string]string{
		"table":    `"$db/watched.db" "SELECT id FROM tasks WHERE id=2 AND done=1"`,
		"view":     `"$db/watched.db" "SELECT 2 FROM open_count WHERE n=0"`,
		"exists":   `"$db/watched.db" "WITH done AS (SELECT 1) SELECT 2 FROM done WHERE NOT EXISTS (SELECT 1 FROM open_tasks)"`,
		"attached": `--attach own="$db/watched.db" "$db/records.db" "SELECT id FROM own.tasks WHERE id=2 AND done=1"`,
		"keyed":    `--change --key id --on updated "$db/watched.db" "SELECT id, done FROM tasks"`,
	} {
		handles[name] = a.subscribe(t, arguments)
	}
	a.run(t, `sqlite3 "$db/watched.db" "UPDATE tasks SET done=1"`)
	for name, handle := range handles {
		delivery := a.wait(t, handle)
		if name == "keyed" {
			if delivery.Reason != queryengine.DeliveryChanged || delivery.TotalCount != 2 {
				t.Errorf("%s delivery = %+v", name, delivery)
			}
			continue
		}
		if !delivery.Complete || len(delivery.Rows) != 1 || delivery.Rows[0][0] != 2.0 {
			t.Errorf("%s delivery = %+v", name, delivery)
		}
	}
}

// A subscription ends, and says why, when a saved object it reads is dropped
// or a view it reads means something else.
func TestLostDefinitionsEndTheirSubscriptions(t *testing.T) {
	a := newWatchApp(t)
	a.run(t, `sqlite3 "$db/watched.db" "CREATE TABLE kept(id INTEGER); CREATE TABLE dropped(id INTEGER); CREATE VIEW inner_view AS SELECT id FROM kept; CREATE VIEW outer_view AS SELECT id FROM inner_view"`)
	dropped := a.subscribe(t, `"$db/watched.db" "SELECT id FROM dropped"`)
	redefined := a.subscribe(t, `"$db/watched.db" "SELECT id FROM outer_view"`)
	unchanged := a.subscribe(t, `"$db/watched.db" "SELECT id FROM kept"`)
	a.run(t, `sqlite3 "$db/watched.db" "DROP TABLE dropped; DROP VIEW inner_view; CREATE VIEW inner_view AS SELECT id+1 AS id FROM kept"`)
	// The drop and the new definition are separate commits, so either may be
	// the one the subscription sees.
	for handle, reasons := range map[string][]queryengine.TerminalReason{
		dropped:   {queryengine.TerminalRelationRemoved},
		redefined: {queryengine.TerminalDefinitionChanged, queryengine.TerminalRelationRemoved},
	} {
		if delivery := a.wait(t, handle); delivery.Reason != queryengine.DeliveryTerminal || !slices.Contains(reasons, delivery.TerminalReason) {
			t.Errorf("delivery = %+v, want an end with one of %v", delivery, reasons)
		}
	}
	a.run(t, `sqlite3 "$db/watched.db" "INSERT INTO kept VALUES(7)"`)
	if delivery := a.wait(t, unchanged); delivery.Reason != queryengine.DeliverySatisfied {
		t.Errorf("unrelated subscription ended with %+v", delivery)
	}
}

// Subscriptions never make the session's own commits fail, and the last state
// is always seen.
func TestSubscriptionsGiveWayToCommits(t *testing.T) {
	a := newWatchApp(t)
	a.run(t, `sqlite3 "$db/watched.db" "CREATE TABLE steps(n INTEGER)"`)
	const commits = 60
	var handles []string
	for range 4 {
		handles = append(handles, a.subscribe(t, fmt.Sprintf(`"$db/watched.db" "SELECT count(*) FROM steps HAVING count(*)=%d"`, commits)))
	}
	statement := strings.Repeat("INSERT INTO steps VALUES(1);", commits/2)
	for range 2 {
		a.run(t, `sqlite3 "$db/watched.db" "`+statement+`"`)
	}
	for _, handle := range handles {
		if delivery := a.wait(t, handle); delivery.Reason != queryengine.DeliverySatisfied {
			t.Errorf("delivery = %+v", delivery)
		}
	}
}

// A change that another program makes reaches a subscription although nobody
// has the project open.
func TestOutsideChangesWakeSubscriptionsOfUnattendedProjects(t *testing.T) {
	a := newWatchApp(t)
	gittest.InitCommit(t, a.dir, "first")
	// The history of changes begins with a file that a session wrote.
	testutil.FailErr(t, "write written.txt", os.WriteFile(filepath.Join(a.dir, "written.txt"), []byte("mine\n"), 0o644))
	testutil.FailErr(t, "record the session's write", a.context.Source.SourceLedger.Record(t.Context(), sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: a.context.Source.ActiveRootID, Path: "written.txt"},
		ProjectID:      a.session.ProjectID, BranchID: a.context.Source.ProjectSourceBranch, SessionID: a.session.ID,
		Op: wire.SourceChangeOpWrite, Origin: wire.SourceChangeOriginAgent, After: []byte("mine\n"),
	}))
	handles := map[string]string{
		"made-outside.txt": a.subscribe(t, `"$db/watched.db" "SELECT path FROM git_status WHERE path='made-outside.txt'"`),
		"written.txt":      a.subscribe(t, `"$db/watched.db" "SELECT path FROM source_changes WHERE path='written.txt' AND actor='external'"`),
	}
	for _, name := range []string{"made-outside.txt", "written.txt"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(a.dir, name), []byte("from outside\n"), 0o644))
	}
	for path, handle := range handles {
		if delivery := a.wait(t, handle); delivery.Reason != queryengine.DeliverySatisfied || len(delivery.Rows) != 1 || delivery.Rows[0][0] != path {
			t.Errorf("%s delivery = %+v", path, delivery)
		}
	}
}

// Files that neither Git nor the project's history knows wake the
// subscriptions that name them: a build's output in a folder made later, a new
// name in a folder, and new content of a file.
func TestSubscriptionsFollowNamedFiles(t *testing.T) {
	a := newWatchApp(t)
	write := func(rel, content string) {
		t.Helper()
		name := filepath.Join(a.dir, filepath.FromSlash(rel))
		testutil.FailErr(t, "folder", os.MkdirAll(filepath.Dir(name), 0o755))
		testutil.FailErr(t, "file", os.WriteFile(name, []byte(content), 0o644))
	}
	write("build/log.txt", "started\n")
	handles := map[string]string{
		"dist/app.js":   a.subscribe(t, `"$db/watched.db" "SELECT path FROM observed_files WHERE path='dist/app.js'"`),
		"build/done":    a.subscribe(t, `"$db/watched.db" "SELECT path FROM observed_files WHERE path LIKE 'build/d%'"`),
		"build/log.txt": a.subscribe(t, `"$db/watched.db" "SELECT path FROM observed_files WHERE path='build/log.txt' AND size>100"`),
	}
	write("dist/app.js", "built")
	write("build/done", "")
	write("build/log.txt", strings.Repeat("line\n", 100))
	for path, handle := range handles {
		if delivery := a.wait(t, handle); delivery.Reason != queryengine.DeliverySatisfied || len(delivery.Rows) != 1 || delivery.Rows[0][0] != path {
			t.Errorf("%s delivery = %+v", path, delivery)
		}
	}
}

// A subscription that would follow more paths than subscriptions may is
// refused, and what it had begun to follow is free for the next one.
func TestSubscriptionsOnTooManyFoldersAreRefused(t *testing.T) {
	a := newWatchApp(t)
	const free = 10
	for i := range 4 * free {
		testutil.FailErr(t, "folder", os.MkdirAll(filepath.Join(a.dir, "many", fmt.Sprint(i)), 0o755))
	}
	// Others follow all paths but a few.
	others, last, dir := pathnotice.New(func(string) {}), pathnotice.New(func(string) {}), t.TempDir()
	defer others.Close()
	for i, full := 0, false; !full; i++ {
		name, set := filepath.Join(dir, fmt.Sprint(i)), others
		if i < free {
			set = last
		}
		testutil.FailErr(t, "file", os.WriteFile(name, nil, 0o600))
		err := set.Arm(name)
		if full = errors.Is(err, pathnotice.ErrLimit); !full {
			testutil.FailErr(t, "follow a file", err)
		}
	}
	last.Close()
	for range 2 {
		if status, handle, raw := a.execute(t, `subscribe --deliver collect "$db/watched.db" "SELECT path FROM observed_files WHERE path LIKE 'many/%/none'"`); status == 0 || handle != "" {
			t.Fatalf("a subscription on too many folders gives %s", raw)
		}
	}
	handle := a.subscribe(t, `"$db/watched.db" "SELECT path FROM observed_files WHERE path='made.txt'"`)
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(a.dir, "made.txt"), nil, 0o644))
	if delivery := a.wait(t, handle); delivery.Reason != queryengine.DeliverySatisfied {
		t.Errorf("delivery = %+v", delivery)
	}
}

// Commits that change two root databases together are seen whole: a
// subscription that joins them never finds one changed without the other.
func TestSubscriptionsReadAttachedDatabasesTogether(t *testing.T) {
	useStagedPythonImageInTestApp(t)
	a := newWatchAppWithRoots(t, "first", "second")
	for _, name := range []string{"first", "second"} {
		a.run(t, `sqlite3 "$db/`+name+`.db" "CREATE TABLE step(n INTEGER); INSERT INTO step VALUES(0)"`)
	}
	const steps = 4
	join := `--attach second="$db/second.db" "$db/first.db" "SELECT a.n, b.n FROM step a, second.step b WHERE `
	torn := a.subscribe(t, join+`a.n<>b.n OR a.n=`+fmt.Sprint(steps)+`"`)
	last := a.subscribe(t, join+`b.n=`+fmt.Sprint(steps)+`"`)
	// A Python program saves what it changed in both databases together.
	for range steps {
		a.python(t, `import os, sqlite3
for name in ("first", "second"):
    database = sqlite3.connect(os.path.join(os.environ["db"], name + ".db"))
    database.execute("UPDATE step SET n=n+1")
    database.commit()
    database.close()`)
	}
	for _, handle := range []string{torn, last} {
		delivery := a.wait(t, handle)
		if delivery.Reason != queryengine.DeliverySatisfied || len(delivery.Rows) != 1 {
			t.Fatalf("delivery = %+v", delivery)
		}
		if values := delivery.Rows[0]; values[0] != float64(steps) || values[1] != float64(steps) {
			t.Errorf("one commit was seen in parts: %+v", values)
		}
	}
}

// A scan committed in the built application reaches a subscription on the
// root's own database and one that attaches it, with the rows an ordinary
// query returns.
func TestCommittedScanWakesRootSubscriptions(t *testing.T) {
	a := newWatchApp(t)
	ctx, app := t.Context(), a.ServeApp
	run := func(program string) string { t.Helper(); return a.run(t, program) }

	scans := scan.NewSQLStore(app.DB)
	testutil.FailErr(t, "request scan", scans.Runs.Insert(ctx, wire.CodeScan{
		ID: "watched-scan", SessionID: a.session.ID, CanonicalPath: a.dir, ScannerID: "lycaon-sast",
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

	requireOneWakeTold(t, app, a.session.ID, handles)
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
func runWatchQueries(t *testing.T, app *ServeApp) func() {
	t.Helper()
	i := slices.IndexFunc(app.runners.runners, func(r backgroundRunner) bool { return r.name == "watch-queries" })
	if i < 0 {
		t.Fatal("query engine runner is not registered")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- app.runners.runners[i].run(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("query engine runner: %v", err)
		}
	})
	t.Cleanup(stop)
	return stop
}

func TestWatchKeepsItsResolvedTablesAcrossRebuilds(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			a := newWatchAppWithRoots(t, "first", "second")
			a.run(t, `sqlite3 "$db/second.db" "CREATE TABLE moved(id INTEGER); CREATE TABLE empty_match(id INTEGER)"`)
			a.run(t, `sqlite3 "$db/first.db" "CREATE TABLE same(id INTEGER PRIMARY KEY); CREATE TABLE extra(id INTEGER PRIMARY KEY); CREATE TABLE retyped(id INTEGER PRIMARY KEY); CREATE TABLE rekeyed(id INTEGER PRIMARY KEY); CREATE TABLE renamed(id INTEGER PRIMARY KEY)"`)
			handles := map[string]string{}
			for _, name := range []string{"moved", "empty_match", "same", "extra", "retyped", "rekeyed", "renamed"} {
				handles[name] = a.subscribe(t, `--attach second="$db/second.db" "$db/first.db" "SELECT id FROM `+name+` WHERE id=7"`)
			}
			if restart {
				a.restart()
			}
			a.run(t, `sqlite3 "$db/first.db" "BEGIN;
CREATE TABLE moved(id INTEGER); INSERT INTO moved VALUES(7);
CREATE TABLE empty_match(id INTEGER);
DROP TABLE same; CREATE TABLE same(id INTEGER PRIMARY KEY); INSERT INTO same VALUES(7);
ALTER TABLE extra ADD COLUMN notes TEXT; INSERT INTO extra(id) VALUES(7);
DROP TABLE retyped; CREATE TABLE retyped(id TEXT PRIMARY KEY); INSERT INTO retyped VALUES('7');
DROP TABLE rekeyed; CREATE TABLE rekeyed(id INTEGER); INSERT INTO rekeyed VALUES(7);
DROP TABLE renamed; CREATE TABLE renamed(new_id INTEGER PRIMARY KEY);
COMMIT"`)
			for name, handle := range handles {
				got := a.wait(t, handle)
				if name == "same" || name == "extra" {
					if got.Reason != queryengine.DeliverySatisfied || len(got.Rows) != 1 || got.Rows[0][0] != 7.0 {
						t.Errorf("%s: expected row 7, got %+v", name, got)
					}
				} else if got.TerminalReason != queryengine.TerminalDefinitionChanged || len(got.Rows) != 0 {
					t.Errorf("%s: expected a definition change without rows, got %+v", name, got)
				}
			}
		})
	}
}
