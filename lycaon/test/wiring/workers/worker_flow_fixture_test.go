package workers

import (
	"context"
	"database/sql"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults/owedtest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// workerFlow drives one coordinator session through the wired tool registry,
// store, lanes and worker executor. Workers follow scripts queued per agent
// type; the coordinator's calls are made by the test.
type workerFlow struct {
	t       *testing.T
	h       *wiring.Harness
	scripts *wiring.QueuedWorkerScripts
	sess    *api.Session
	dir     string
	actor   workerrecords.Actor
	ctx     context.Context
	call    tools.ToolContext
}

func newWorkerFlow(t *testing.T, name string, beforeSession ...func(dir string)) *workerFlow {
	t.Helper()
	state := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(state, "config"))
	return openWorkerFlow(t, state, name, "", beforeSession...)
}

// timedWorkerFlow is newWorkerFlow on a host whose program waits follow clock.
func timedWorkerFlow(t *testing.T, name string, clock commandprogram.Clock) *workerFlow {
	t.Helper()
	state := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(state, "config"))
	var h *wiring.Harness
	scripts := wiring.NewQueuedWorkerScripts()
	h = wiring.BuildForTestAt(t, state, wiring.WithLLMClient(scripts.Mock(&h)), wiring.WithoutCoordinatorLoop(), wiring.WithProgramClock(clock))
	f := workerFlowOn(t, h, name)
	f.scripts = scripts
	return f
}

func openWorkerFlow(t *testing.T, state, name, sessionID string, beforeSession ...func(dir string)) *workerFlow {
	t.Helper()
	var h *wiring.Harness
	scripts := wiring.NewQueuedWorkerScripts()
	h = wiring.BuildForTestAt(t, state, wiring.WithLLMClient(scripts.Mock(&h)), wiring.WithoutCoordinatorLoop())
	f := reopenedWorkerFlow(t, h, name, sessionID, beforeSession...)
	f.scripts = scripts
	return f
}

// workerFlowOn is newWorkerFlow on a host whose model the test answers for.
func workerFlowOn(t *testing.T, h *wiring.Harness, name string, beforeSession ...func(string)) *workerFlow {
	t.Helper()
	return reopenedWorkerFlow(t, h, name, "", beforeSession...)
}

// reopenedWorkerFlow works in the chat sessionID, or in a new one without it.
func reopenedWorkerFlow(t *testing.T, h *wiring.Harness, name, sessionID string, beforeSession ...func(string)) *workerFlow {
	t.Helper()
	off := false
	testutil.FailErr(t, "disable scanners", h.Boards.Snapshot.SecurityScanners.PutGlobal(settings.SecurityScannersUserOverlay{Enabled: &off}))
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, name)
	var sess *api.Session
	var err error
	if sessionID == "" {
		wiring.WriteTestProjectApprovalsAllowWrite(t, dir)
		// No reading worker starts in a folder that the index found empty, and a
		// test seeds its files only after the index began to look.
		testutil.FailErr(t, "write the first file", os.WriteFile(filepath.Join(dir, "LICENSE"), []byte("Free to use\n"), 0o600))
		for _, fn := range beforeSession {
			if fn != nil {
				fn(dir)
			}
		}
		sess, err = h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
		testutil.FailErr(t, "create session", err)
		h.SeedProgress(t, ctx, sess.ID)
	} else {
		sess, err = sessionstore.NewSQL(h.DB).Sessions.Get(ctx, sessionID)
		testutil.FailErr(t, "reopen session", err)
	}
	return &workerFlow{
		t: t, h: h, sess: sess, dir: dir, ctx: ctx,
		actor: workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID},
		call:  h.CoordinatorToolContext(t, ctx, sess, dir),
	}
}

// seed writes a project file before any worker runs.
func (f *workerFlow) seed(rel, content string) {
	f.t.Helper()
	testutil.FailErr(f.t, "seed "+rel, os.WriteFile(filepath.Join(f.dir, rel), []byte(content), 0o600))
}

// primary reads a file of the project as landed, and whether it exists.
func (f *workerFlow) primary(rel string) (string, bool) {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.dir, rel))
	if os.IsNotExist(err) {
		return "", false
	}
	testutil.FailErr(f.t, "read "+rel, err)
	return string(raw), true
}

func (f *workerFlow) wantPrimary(rel, content string) {
	f.t.Helper()
	if got, _ := f.primary(rel); got != content {
		f.t.Fatalf("%s on the project = %q, want %q", rel, got, content)
	}
}

// newCall is the next tool call of the coordinator, in a turn that sees the workers as they are.
func (f *workerFlow) newCall() tools.ToolContext {
	f.t.Helper()
	call := f.call
	call.Identity.ToolCallID = uuid.NewString()
	call.Turn.TurnWorkerRoster = wiring.ObserveTurnWorkerRoster(f.t, f.ctx, f.h, f.sess.ID)
	return call
}

// starts inserts a worker with these columns.
func (f *workerFlow) starts(columns map[string]any) {
	f.t.Helper()
	_, err := f.h.StartWorker(f.t, f.newCall(), columns)
	testutil.FailErr(f.t, "start the worker", err)
}

// instruct inserts an instruction to a worker.
func (f *workerFlow) instruct(worker, text string) {
	f.t.Helper()
	_, err := f.h.InstructWorker(f.t, f.newCall(), map[string]any{"worker_id": worker, "text": text})
	testutil.FailErr(f.t, "instruct "+worker, err)
}

// stop asks a worker to stop.
func (f *workerFlow) stop(worker, reason string) {
	f.t.Helper()
	_, err := f.h.StopWorker(f.t, f.newCall(), worker, reason)
	testutil.FailErr(f.t, "stop "+worker, err)
}

// refusedStart is why a worker with these columns does not start.
func (f *workerFlow) refusedStart(columns map[string]any, code policycode.Code) *toolrejection.ToolReject {
	f.t.Helper()
	_, err := f.h.StartWorker(f.t, f.newCall(), columns)
	return refusedWith(f.t, err, code)
}

// refusedInstruction is why a worker takes no instruction.
func (f *workerFlow) refusedInstruction(worker, text string, code policycode.Code) *toolrejection.ToolReject {
	f.t.Helper()
	_, err := f.h.InstructWorker(f.t, f.newCall(), map[string]any{"worker_id": worker, "text": text})
	return refusedWith(f.t, err, code)
}

func refusedWith(t *testing.T, err error, code policycode.Code) *toolrejection.ToolReject {
	t.Helper()
	rej := toolrejection.AsToolReject(err)
	if rej == nil || rej.Code != code {
		t.Fatalf("row = %v, want a refusal with code %s", err, code)
	}
	return rej
}

// decide decides on a result by a row of the coordinator.
func (f *workerFlow) decide(relation recordrelations.Name, resultID string, columns map[string]any) {
	f.t.Helper()
	row := map[string]any{"overlay_id": resultID}
	maps.Copy(row, columns)
	_, err := f.h.Decide(f.t, f.newCall(), relation, row)
	testutil.FailErr(f.t, "insert into "+string(relation), err)
}

func (f *workerFlow) land(resultID string, columns map[string]any) {
	f.t.Helper()
	f.decide(recordrelations.Landings, resultID, columns)
}

func (f *workerFlow) reject(resultID, reason string) {
	f.t.Helper()
	f.decide(recordrelations.Rejections, resultID, map[string]any{"reason": reason})
}

func (f *workerFlow) shelve(resultID, reason string) {
	f.t.Helper()
	f.decide(recordrelations.Shelvings, resultID, map[string]any{"reason": reason})
}

// changes is what landing a result would do now.
func (f *workerFlow) changes(resultID string) tooloutput.OverlayToolResult {
	f.t.Helper()
	out, err := worker.PreviewResult(f.ctx, f.h.Workers.Merge, f.h.Workers.Ops, f.sess.ID, resultID)
	testutil.FailErr(f.t, "look at the changes", err)
	projected, err := worker.ProjectOverlayToolResult(out)
	testutil.FailErr(f.t, "project the changes", err)
	return projected
}

// start starts a worker
func (f *workerFlow) start(name, agentType, goal string, writePaths ...string) {
	f.t.Helper()
	args := wiring.TaskToolArgs(agentType, goal, writePaths...)
	args["name"] = name
	if _, write := args["scope"]; !write {
		args["scope"] = map[string]any{"mode": "read"}
	}
	f.starts(args)
}

// drain runs every admitted round to its end.
func (f *workerFlow) drain() {
	f.t.Helper()
	testutil.FailErr(f.t, "drain workers", wiring.DrainPendingWorkerJobs(f.ctx, f.h, f.sess.ProjectID, ""))
}

// worker reads a worker's records and derived state by name.
func (f *workerFlow) worker(name string) workerops.Snapshot {
	f.t.Helper()
	workers, err := f.h.Workers.Records.Workers(f.ctx, f.actor)
	testutil.FailErr(f.t, "list workers", err)
	for _, w := range workers {
		if w.Name == name {
			snap, err := f.h.Boards.WorkerReader().Read(f.ctx, f.actor, w)
			testutil.FailErr(f.t, "read worker "+name, err)
			return snap
		}
	}
	f.t.Fatalf("no worker named %s among %d", name, len(workers))
	return workerops.Snapshot{}
}

func (f *workerFlow) workerCount() int {
	f.t.Helper()
	workers, err := f.h.Workers.Records.Workers(f.ctx, f.actor)
	testutil.FailErr(f.t, "list workers", err)
	return len(workers)
}

func (f *workerFlow) wantState(name string, state api.WorkerState, reason workerstate.Reason) workerops.Snapshot {
	f.t.Helper()
	snap := f.worker(name)
	if snap.View.State != state || snap.View.Reason != reason {
		f.t.Fatalf("worker %s is %s (%s), want %s (%s)", name, snap.View.State, snap.View.Reason, state, reason)
	}
	return snap
}

// result returns the worker's round of that ordinal, which must have settled
// with a result.
func (f *workerFlow) result(name string, ordinal int) workerrecords.Round {
	f.t.Helper()
	snap := f.worker(name)
	if len(snap.Rounds) < ordinal {
		f.t.Fatalf("worker %s has %d rounds, want round %d", name, len(snap.Rounds), ordinal)
	}
	round := snap.Rounds[ordinal-1]
	if round.SettledAt == "" || round.ResultID == "" {
		f.t.Fatalf("worker %s round %d has no result: %+v", name, ordinal, round)
	}
	return round
}

// disposition is what the coordinator did with a result.
func (f *workerFlow) disposition(name, resultID string) workerrecords.Disposition {
	f.t.Helper()
	return f.worker(name).Dispositions[resultID]
}

func (f *workerFlow) wantChange(name, resultID, state string) {
	f.t.Helper()
	if got := f.disposition(name, resultID).ChangeState; got != state {
		f.t.Fatalf("changes of %s result %s are %q, want %q", name, resultID, got, state)
	}
}

// lane is the worker's current workspace generation.
func (f *workerFlow) lane(name string) workerrecords.PreparationRecord {
	f.t.Helper()
	prep, ok, err := f.h.Workers.Records.LatestPreparation(f.ctx, f.actor, f.worker(name).Worker.ID)
	testutil.FailErr(f.t, "lane of "+name, err)
	if !ok {
		f.t.Fatalf("worker %s has no lane", name)
	}
	return prep
}

// account updates the checklist with the unaccounted worker result handles,
// which accounts for every worker finish the coordinator has been shown.
func (f *workerFlow) account(item string) {
	f.t.Helper()
	unaccounted := owedtest.Waiting(f.t, f.h.Sessions.Manager.Coordinator.ProgressClosure, f.sess.ID)
	if len(unaccounted) == 0 {
		f.t.Fatal("no worker finish awaits acknowledgement")
	}
	f.h.WritePlan(f.t, f.ctx, f.sess.ID, "## Progress\n- [x] "+item+"\n")
	jobs := make([]string, len(unaccounted))
	for i, u := range unaccounted {
		actor := workerrecords.Actor{SessionID: f.sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: f.sess.ID}
		ref, err := f.h.Workers.Records.ResolveResultForAckTx(f.ctx, nil, actor, u.Handle)
		testutil.FailErr(f.t, "find result "+u.Handle, err)
		jobs[i] = ref.JobID
	}
	testutil.FailErr(f.t, "account for results", db.InTx(f.ctx, f.h.DB, nil, nil, func(_ *db.Queries, tx *sql.Tx) error {
		return f.h.Workers.Records.AccountJobsTx(f.ctx, tx, jobs)
	}))
}

// accountAny is account where the plan may wait for no result: it waits only for
// a complete one that came while a step was open.
func (f *workerFlow) accountAny(item string) {
	f.t.Helper()
	if len(owedtest.Waiting(f.t, f.h.Sessions.Manager.Coordinator.ProgressClosure, f.sess.ID)) > 0 {
		f.account(item)
	}
}

// writes is a worker command that replaces a file's content. The content may
// not hold a single quote.
func writes(rel, content string) api.ToolCall {
	format := strings.NewReplacer(`\`, `\\`, "%", "%%", "\n", `\n`).Replace(content)
	return api.ToolCall{ID: uuid.NewString(), Name: "command", Args: map[string]any{"command": "printf '" + format + "' > " + rel}}
}

func reads(rel string) api.ToolCall {
	return api.ToolCall{ID: uuid.NewString(), Name: "command", Args: map[string]any{"command": "cat " + rel}}
}

// delivers is a worker's delivery of its result.
func delivers(status, summary string) api.ToolCall {
	return wiring.Delivery(uuid.NewString(), map[string]any{"leg_status": status, "summary": summary, "objectives_met": []any{summary}})
}

func asks(question, class string) api.ToolCall {
	return runsOnRecords("INSERT INTO decision_requests(question, blocker_class) VALUES ('" + question + "', '" + class + "');")
}
