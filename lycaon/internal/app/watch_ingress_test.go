package app

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

type watchIngressProbe struct {
	store   *watch.Store
	owner   watch.Owner
	matched map[string]bool
}

func (p watchIngressProbe) register(t *testing.T, cond awaitstore.Condition, auth watch.Authority) watch.RegisterReceipt {
	t.Helper()
	receipt, err := p.store.Register(t.Context(), watch.RegisterRequest{
		Owner: p.owner, InvocationID: "ingress-" + cond.Kind + "-" + cond.Path,
		Conditions: []awaitstore.Condition{cond}, Authority: auth,
	})
	testutil.FailErr(t, "register ingress watch", err)
	if receipt.PendingMatches != 0 {
		t.Fatalf("%s was already matched before its event", cond.Kind)
	}
	return receipt
}

func (p watchIngressProbe) expectMatch(t *testing.T, receipt watch.RegisterReceipt, kind string) {
	t.Helper()
	view, err := p.store.Inspect(t.Context(), p.owner, receipt.Handle)
	testutil.FailErr(t, "read durable watch state", err)
	if view.PendingMatches != 1 || view.LatestMatch == nil ||
		view.LatestMatch.WatchID != receipt.WatchID || view.LatestMatch.SourceKind != kind || view.LatestMatch.OccurrenceID == "" {
		t.Errorf("%s watch %s: want one persisted match from its producer, got %+v", kind, receipt.WatchID, view)
	}
	p.matched[kind] = true
}

// Discover producer coverage from the actual registered watch schema. Polling
// and timers are owned by the watch scheduler and exercised with its fake clock
// in WW03, WW05 and the source integration tests, without an app startup hook.
func (p watchIngressProbe) checkInventory(t *testing.T, built *ServeApp) {
	t.Helper()
	meta, ok := built.ToolRegistry.Meta("watch")
	if !ok {
		t.Fatal("watch tool not registered by Build")
	}
	properties, _ := meta.ArgsSchema["properties"].(map[string]any)
	conditions, _ := properties["conditions"].(map[string]any)
	items, _ := conditions["items"].(map[string]any)
	fields, _ := items["properties"].(map[string]any)
	kind, _ := fields["kind"].(map[string]any)
	vocabulary, _ := kind["enum"].([]any)
	if len(vocabulary) == 0 {
		t.Fatal("registered watch schema declares no condition kinds")
	}
	declared := make(map[string]bool, len(vocabulary))
	for _, value := range vocabulary {
		name, ok := value.(string)
		if !ok {
			t.Errorf("invalid condition kind %v", value)
			continue
		}
		declared[name] = true
		switch name {
		case "timer", "http_ready", "port_ready":
			continue
		}
		if !p.matched[name] {
			t.Errorf("%s: missing durable match witness through startup wiring", name)
		}
	}
	for name := range p.matched {
		if !declared[name] {
			t.Errorf("%s: matched by a producer but missing from the registered schema", name)
		}
	}
}

func assertBuiltWatchWorkspaceProducers(t *testing.T, probe watchIngressProbe, root string) {
	t.Helper()
	ctx := t.Context()
	roots := []projectroot.RootRef{{ID: "repo", Label: "repo", Path: root, IsPrimary: true}}
	auth := watch.Authority{ProjectDir: root, Roots: []watch.WatchRootGrant{{Label: "repo", RootID: "repo", Path: root}}}

	// Test sourcefeed and repochange independently so neither signal can mask
	// a broken producer for the other.
	feedPath := filepath.Join(root, "watch-ingress-feed.txt")
	testutil.FailErr(t, "seed feed file", os.WriteFile(feedPath, []byte("before\n"), 0o600))
	feedWatch := probe.register(t, awaitstore.Condition{Kind: "file_change", Root: "repo", Path: "watch-ingress-feed.txt"}, auth)
	testutil.FailErr(t, "write changed feed content", os.WriteFile(feedPath, []byte("after\n"), 0o600))
	testutil.FailErr(t, "publish workspace sourcefeed signal", sourcefeed.EmitProjectSignal(ctx, probe.owner.ProjectID, roots))
	probe.expectMatch(t, feedWatch, "file_change")

	repoPath := filepath.Join(root, "watch-ingress-repo.txt")
	testutil.FailErr(t, "seed repochange file", os.WriteFile(repoPath, []byte("before\n"), 0o600))
	repoWatch := probe.register(t, awaitstore.Condition{Kind: "file_change", Root: "repo", Path: "watch-ingress-repo.txt"}, auth)
	testutil.FailErr(t, "write changed repochange content", os.WriteFile(repoPath, []byte("after\n"), 0o600))
	repochange.Notify(ctx, repochange.Event{Kind: repochange.WorktreeChanged, ProjectDir: root})
	probe.expectMatch(t, repoWatch, "file_change")

	// The ref producer reads loose refs directly. Seed two valid object names
	// without requiring the bundled Git executable in the short test gate.
	const branch = "refs/heads/main"
	gitDir := filepath.Join(root, ".git")
	refPath := filepath.Join(gitDir, branch)
	testutil.FailErr(t, "create loose refs directory", os.MkdirAll(filepath.Dir(refPath), 0o700))
	testutil.FailErr(t, "seed Git HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: "+branch+"\n"), 0o600))
	testutil.FailErr(t, "seed Git ref", os.WriteFile(refPath, []byte(strings.Repeat("a", 40)+"\n"), 0o600))
	ref := probe.register(t, awaitstore.Condition{Kind: "git_ref", Root: "repo", Ref: branch}, auth)
	testutil.FailErr(t, "move Git ref", os.WriteFile(refPath, []byte(strings.Repeat("b", 40)+"\n"), 0o600))
	repochange.Notify(ctx, repochange.Event{Kind: repochange.HeadMoved, ProjectDir: root})
	probe.expectMatch(t, ref, "git_ref")
}

func assertBuiltWatchScanProducer(t *testing.T, built *ServeApp, probe watchIngressProbe, root string) {
	t.Helper()
	ctx := t.Context()
	scanRow := api.CodeScan{
		ID: "watch-ingress-scan", SessionID: probe.owner.SessionID, CanonicalPath: root,
		Categories: []api.ScanCategory{api.ScanCategorySecurity}, Status: api.CodeScanStatusPending,
		CreatedAt: time.Now().UTC(), HeadSHA: "test-head", Trigger: api.ScanTriggerManual,
	}
	testutil.FailErr(t, "seed requested scan", scan.NewSQLStore(built.DB).Runs.Insert(ctx, scanRow, nil, ""))
	receipt := probe.register(t, awaitstore.Condition{Kind: "scan_done"}, watch.Authority{})
	scans := built.Sessions.Manager.Coordinator.Scans
	for _, status := range append(api.AllCodeScanStatusValues(), "", "future") {
		scanRow.Status = status
		fact, ok := scanCompletionFact(scanRow)
		if status.IsTerminal() {
			if !ok || fact.ScanID != scanRow.ID || fact.Status != string(status) {
				t.Fatalf("terminal scan %q lost its identity or status: %+v", status, fact)
			}
			continue
		}
		testutil.FailErr(t, "tell of scan status "+string(status), scans.OnWatchScanFinished(ctx, scanRow.SessionID, scanRow))
		view, err := probe.store.Inspect(ctx, probe.owner, receipt.Handle)
		testutil.FailErr(t, "inspect the scan watch", err)
		if ok || view.PendingMatches != 0 {
			t.Fatalf("scan status %q produced completion evidence", status)
		}
	}
	scanRow.Status = api.CodeScanStatusComplete
	_, err := built.DB.ExecContext(ctx, "UPDATE code_scans SET status = ? WHERE id = ?", scanRow.Status, scanRow.ID)
	testutil.FailErr(t, "persist completed scan", err)
	scans.Finished(ctx, scanRow)
	probe.expectMatch(t, receipt, "scan_done")
	replay, err := probe.store.Register(ctx, watch.RegisterRequest{
		Owner: probe.owner, InvocationID: "replay-scan", Conditions: []awaitstore.Condition{{Kind: "scan_done"}},
	})
	testutil.FailErr(t, "reconcile completed scan", err)
	probe.expectMatch(t, replay, "scan_done")
}

func assertBuiltWatchWorkerProducers(t *testing.T, built *ServeApp, probe watchIngressProbe) {
	t.Helper()
	ctx := t.Context()
	store, ok := built.DB.(*db.Store)
	if !ok {
		t.Fatalf("built.DB = %T, want *db.Store", built.DB)
	}
	const child, job = "watch-ingress-child", "watch-ingress-job"
	testdbseed.InsertChildSession(t, built.DB, child, probe.owner.SessionID)
	startWatchWorker(t, store, probe.owner.SessionID, child, job)
	receipt := probe.register(t, awaitstore.Condition{Kind: "worker_decision_needed"}, watch.Authority{})
	if _, putErr := built.Sessions.Decisions.Put(ctx, api.WorkerDecisionRequest{
		ChildSessionID: child, WorkerID: job, Question: "Choose an option", Options: []string{"continue", "stop"},
	}); putErr != nil {
		testutil.FailErr(t, "publish worker decision", putErr)
	}
	probe.expectMatch(t, receipt, "worker_decision_needed")

	// While a worker decision remains unresolved, all_workers_idle intentionally
	// interrupts immediately with decision_pending instead of parking.
	interrupted, err := probe.store.Register(ctx, watch.RegisterRequest{
		Owner:        probe.owner,
		InvocationID: "ingress-all-workers-idle-decision-interrupt",
		Conditions:   []awaitstore.Condition{{Kind: "all_workers_idle"}},
	})
	testutil.FailErr(t, "register all_workers_idle during pending decision", err)
	if interrupted.PendingMatches != 1 {
		t.Fatalf("all_workers_idle pending matches during open decision = %d, want 1", interrupted.PendingMatches)
	}
	interruptedView, err := probe.store.Inspect(ctx, probe.owner, interrupted.Handle)
	testutil.FailErr(t, "inspect decision-interrupted all_workers_idle", err)
	if interruptedView.LatestMatch == nil ||
		interruptedView.LatestMatch.SourceKind != "worker_decision_needed" ||
		interruptedView.LatestMatch.Outcome != "decision_pending" {
		t.Fatalf("decision-interrupted all_workers_idle match = %+v, want source_kind=worker_decision_needed outcome=decision_pending", interruptedView.LatestMatch)
	}
	_, err = probe.store.Cancel(ctx, probe.owner, interrupted.Handle)
	testutil.FailErr(t, "cancel decision-interrupted all_workers_idle watch", err)

	// The coordinator's answer closes the decision for the watch too.
	asked, open, err := built.Sessions.Decisions.GetByJob(ctx, job)
	testutil.FailErr(t, "read open decision", err)
	if !open {
		t.Fatal("the asked decision is not open")
	}
	_, err = built.DB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'held', hold_reason = 'decision' WHERE id = ?`, job)
	testutil.FailErr(t, "park the asking worker", err)
	testutil.FailErr(t, "answer worker decision", worker.NewSQLDecisionResolver(store.NewSQL(built.DB), built.Workers.Queue).Resolve(ctx, asked, api.Message{
		ID: "watch-ingress-answer", Role: api.MessageRoleUser, Content: "continue", CreatedAt: time.Now().UTC(),
	}))
	_, err = built.DB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'running', hold_reason = '' WHERE id = ?`, job)
	testutil.FailErr(t, "resume the worker", err)
	view, err := probe.store.Inspect(ctx, probe.owner, receipt.Handle)
	testutil.FailErr(t, "inspect closed decision", err)
	if len(view.DecisionStatus) != 1 || view.PendingMatches != 1 {
		t.Fatalf("closing decision lost its pending evidence: %+v", view)
	}
	for _, status := range view.DecisionStatus {
		if status != "closed" {
			t.Fatalf("stale decision status: %+v", view.DecisionStatus)
		}
	}

	notice := probe.register(t, awaitstore.Condition{Kind: "next_worker_done", Handles: []string{job}}, watch.Authority{})
	testutil.FailErr(t, "raise round notice", built.Sessions.Manager.Coordinator.Workers.RoundNotice(ctx, probe.owner.SessionID, kick.WorkerRoundNoticeFacts{JobID: job}))
	var recorded int
	testutil.FailErr(t, "read recorded notices", built.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_log WHERE kind = 'notice' AND task_id = ?`, job).Scan(&recorded))
	if recorded != 1 {
		t.Errorf("host recorded %d notices, want 1", recorded)
	}
	probe.expectMatch(t, notice, "next_worker_done")

	idle := probe.register(t, awaitstore.Condition{Kind: "all_workers_idle"}, watch.Authority{})
	overlay := probe.register(t, awaitstore.Condition{Kind: "overlay_promote_pending"}, watch.Authority{})
	finishWatchWorker(t, store, job, api.WorkerStatusComplete)
	_, err = built.DB.ExecContext(ctx, `UPDATE worker_jobs
		SET merge_status = 'pending', workspace_relpath = ?, scope_json = '{"mode":"write"}'
		WHERE id = ?`, enginepaths.WorkerBranchesDirName+"/"+job, job)
	testutil.FailErr(t, "publish worker outcome state", err)
	_, err = built.DB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at)
		SELECT 'watch-ingress-result', id, status, created_at FROM worker_jobs WHERE id = ?`, job)
	testutil.FailErr(t, "record worker result", err)
	testutil.FailErr(t, "acknowledge worker outcome", built.Workers.Queue.MarkOutcomeDelivered(ctx, job))
	built.Sessions.Manager.Coordinator.Workers.Terminal(ctx, probe.owner.SessionID, job)
	probe.expectMatch(t, idle, "all_workers_idle")
	probe.expectMatch(t, overlay, "overlay_promote_pending")

	_, err = built.DB.ExecContext(ctx, "UPDATE worker_jobs SET status = 'failed', merge_status = NULL WHERE id = ?", job)
	testutil.FailErr(t, "seed retained worker failure", err)
	failure, err := probe.store.Register(ctx, watch.RegisterRequest{
		Owner: probe.owner, InvocationID: "ingress-retained-worker-failure",
		Conditions: []awaitstore.Condition{{Kind: "worker_failed", Handles: []string{job}}},
	})
	testutil.FailErr(t, "register against retained failure", err)
	probe.expectMatch(t, failure, "worker_failed")
}

func assertBuiltSilentOutput(t *testing.T, built *ServeApp, probe watchIngressProbe) {
	t.Helper()
	ctx := t.Context()
	bg := built.Sessions.Manager.Processes.Background
	handle, err := bg.StartProgram(ctx, bgprocess.ProgramJobSpec{
		SessionID: probe.owner.SessionID, ProjectID: probe.owner.ProjectID, OriginTool: "command", CommandLine: "silent-exit",
		Run: func(context.Context, io.Writer, io.Writer) (bgprocess.ProgramJobResult, error) {
			return bgprocess.ProgramJobResult{}, nil
		},
	})
	testutil.FailErr(t, "start silent program", err)
	_, _, err = bg.Lifecycle.Wait(ctx, probe.owner.SessionID, handle)
	testutil.FailErr(t, "finish silent program", err)
	silent := awaitstore.Condition{Kind: "process_output", Handle: handle}
	receipt, err := probe.store.Register(ctx, watch.RegisterRequest{Owner: probe.owner, Conditions: []awaitstore.Condition{silent}})
	testutil.FailErr(t, "watch silent exit", err)
	view, err := probe.store.Inspect(ctx, probe.owner, receipt.Handle)
	testutil.FailErr(t, "inspect silent output", err)
	if view.State != watch.StateTerminal || view.Outcome != watch.OutcomeCompleted || view.PendingMatches != 0 {
		t.Fatalf("silent exit did not immediately complete the watch: %+v", view)
	}
	other, err := probe.store.Register(ctx, watch.RegisterRequest{Owner: probe.owner, Conditions: []awaitstore.Condition{silent, {Kind: "timer", DelayMS: 60000}}})
	testutil.FailErr(t, "watch alternative", err)
	view, err = probe.store.Inspect(ctx, probe.owner, other.Handle)
	testutil.FailErr(t, "inspect surviving alternative", err)
	if view.State != watch.StateLive || view.PendingMatches != 0 {
		t.Fatalf("silent exit consumed another alternative: %+v", view)
	}
	_, err = probe.store.Cancel(ctx, probe.owner, other.Handle)
	testutil.FailErr(t, "retire alternate timer", err)
}

// Capture the real lookup's empty result, then let the process publish its
// exit before registration can insert its subscription.
func assertBuiltExitDuringRegistration(t *testing.T, built *ServeApp, probe watchIngressProbe) {
	t.Helper()
	ctx := t.Context()
	processes := built.Sessions.Manager.Processes
	bg := processes.Background
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	handle, err := bg.StartProgram(ctx, bgprocess.ProgramJobSpec{
		SessionID: probe.owner.SessionID, ProjectID: probe.owner.ProjectID, OriginTool: "command", CommandLine: "exit-during-registration",
		Run: func(context.Context, io.Writer, io.Writer) (bgprocess.ProgramJobResult, error) {
			<-release
			return bgprocess.ProgramJobResult{}, nil
		},
	})
	testutil.FailErr(t, "start process", err)
	var observed atomic.Bool
	probe.store.SetProcessLookup(func(ctx context.Context, sessionID, key string) (watch.ProcessCompletionFact, bool, error) {
		fact, done, err := processes.ProcessCompletion(ctx, sessionID, key)
		if err == nil && key == handle && !done && observed.CompareAndSwap(false, true) {
			finish()
			_, _, err = bg.Lifecycle.Wait(ctx, sessionID, key)
		}
		return fact, done, err
	})
	defer probe.store.SetProcessLookup(processes.ProcessCompletion)
	receipt, err := probe.store.Register(ctx, watch.RegisterRequest{
		Owner: probe.owner, Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{handle}}},
	})
	testutil.FailErr(t, "subscribe across exit", err)
	if !observed.Load() {
		t.Fatal("process was not observed before subscription")
	}
	probe.expectMatch(t, receipt, "process_done")
}
