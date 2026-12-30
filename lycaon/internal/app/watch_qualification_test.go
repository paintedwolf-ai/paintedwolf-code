package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/sessions"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/queue"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/submissions"
	"github.com/lycaon/lycaon/internal/session/submissionstate"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

type watchQualificationPrice struct{}

func (watchQualificationPrice) EstimateCost(string, string, cost.TokenUsage) (cost.CostEstimate, error) {
	return cost.CostEstimate{EstimatedUSD: 1, Currency: "USD"}, nil
}
func (watchQualificationPrice) NoCharge(string, string) bool { return false }

type watchQualificationTurn struct {
	db               *db.Store
	arrived          chan string
	release          chan struct{}
	chargeBeforeWait bool
}

func (q *watchQualificationTurn) PollCheckpoint(ctx context.Context, id string) (*hitl.CheckpointResponse, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-q.release:
	}
	var result hitl.CheckpointResponse
	err := q.db.QueryRowContext(ctx, "SELECT status FROM checkpoints WHERE id=?", id).Scan(&result.Status)
	if err == nil && result.Status != api.CheckpointStatusApproved {
		return nil, fmt.Errorf("unexpected decision %s", result.Status)
	}
	return &result, err
}

func (q *watchQualificationTurn) execute(ctx context.Context, _ lifecycle.Turn, sid string, in promptinput.Input, lock *promptstate.Lock) (*promptresult.Result, error) {
	defer lock.Unlock()
	project := testdbseed.DefaultProjectID
	if q.chargeBeforeWait {
		if _, err := q.charge(ctx, sid, in); err != nil {
			return nil, err
		}
	}
	checkpoint := uuid.NewString()
	_, err := q.db.ExecContext(ctx, `INSERT INTO checkpoints(id,session_id,project_id,kind,status,created_at)
 VALUES(?,?,?,'tool_approval','pending',?)`, checkpoint, sid, project, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	ctx = hitl.WithCheckpointWaitNotification(ctx, func(_ context.Context, id string) { q.arrived <- id })
	if _, err = hitl.WaitForCheckpoint(ctx, q, checkpoint); err != nil {
		return nil, err
	}
	if q.chargeBeforeWait {
		return &promptresult.Result{}, nil
	}
	return q.charge(ctx, sid, in)
}

func (q *watchQualificationTurn) charge(ctx context.Context, sid string, in promptinput.Input) (*promptresult.Result, error) {
	project := testdbseed.DefaultProjectID
	tracker := cost.NewSQLTracker(q.db, watchQualificationPrice{})
	nanos := int64(1_000_000_000)
	event := cost.UsageEvent{ID: uuid.NewString(), SessionID: sid, ProjectID: project, ProviderID: "mock", Model: "priced", Caller: cost.CallerCoordinator, PromptTokens: 1, EstimatedNanoUSD: &nanos}
	if _, err := cost.OpenReceipt(ctx, tracker, event); err != nil {
		return nil, err
	}
	completion, err := llm.NewMockProvider(nil).Complete(ctx, modelcall.CompletionRequest{Model: event.Model, Messages: []api.Message{{Role: api.MessageRoleUser, Content: in.Text}}})
	if err != nil {
		return nil, err
	}
	if completion.Content == "" {
		return nil, errors.New("empty mock result")
	}
	if err := tracker.RecordUsage(ctx, event); err != nil {
		return nil, err
	}
	spend, err := cost.ActiveWatchSpend(ctx, q.db, sid)
	if err != nil {
		return nil, fmt.Errorf("read attributed spend: %w", err)
	}
	if spend.RunID != in.SubmissionID || spend.NanoUSD != nanos {
		return nil, fmt.Errorf("wrong run attribution %+v", spend)
	}
	event.ID = uuid.NewString()
	if _, err := cost.OpenReceipt(ctx, tracker, event); err == nil {
		return nil, errors.New("second receipt exceeded cap")
	} else if !errors.Is(err, cost.ErrWatchAccounting) {
		return nil, fmt.Errorf("check second receipt: %w", err)
	}
	return &promptresult.Result{}, nil
}

func exerciseWatchTransitions(t *testing.T, ws *watch.Store, owner watch.Owner, auth watch.Authority, root string) {
	t.Helper()
	ctx := t.Context()
	write := func(value string) {
		testutil.FailErr(t, "change tracked file", os.WriteFile(filepath.Join(root, "status.txt"), []byte(value), 0600))
		testutil.FailErr(t, "notify source", ws.NotifyWorkspaceChange(ctx, owner.ProjectID, root))
	}
	write("ready")
	file, err := ws.Register(ctx, watch.RegisterRequest{Owner: owner, Authority: auth, Repeat: true, Delivery: watch.DeliveryCollect, Conditions: []awaitstore.Condition{{Kind: "file_change", Root: "reports", Path: "status.txt"}}})
	testutil.FailErr(t, "register file watch", err)
	write("changed")
	batch, ok, err := watch.ReserveCollectBatch(ctx, ws, owner, inject.WatchDestination{Key: "qualification-collect"})
	if err != nil || !ok || len(batch.Matches) != 1 || batch.Matches[0].WatchID != file.WatchID {
		t.Fatalf("collect %+v: %v", batch, err)
	}
	testutil.FailErr(t, "collect delivery", watch.CommitCollectBatch(ctx, ws, owner.SessionID, batch.DeliveryID))
	first := batch.Matches[0]
	last := first
	for _, value := range []string{"ready", "changed"} {
		write(value)
		selected, err := ws.SelectOrPark(ctx, watch.SelectRequest{Owner: owner, Handles: []string{file.Handle}})
		if err != nil || selected.Parked || len(selected.Matches) != 1 || selected.DeliveryID == batch.DeliveryID {
			t.Fatalf("selected delivery %+v: %v", selected, err)
		}
		m := selected.Matches[0]
		if m.WatchID != file.WatchID || m.Seq <= last.Seq || m.OccurrenceID == first.OccurrenceID || m.MatchID == last.MatchID {
			t.Fatalf("transition %+v after %+v", m, last)
		}
		testutil.FailErr(t, "settle selection", watch.CommitCollectBatch(ctx, ws, owner.SessionID, selected.DeliveryID))
		last = m
	}
}

func qualificationHost(ctx context.Context, database *db.Store, engine *watch.StandingEngine) (*watchQualificationTurn, *sync.WaitGroup, watch.StandingCallbacks) {
	repos := sessionstore.NewSQL(database)
	q := &watchQualificationTurn{db: database, arrived: make(chan string, 1)}
	subs := submissions.New(repos.Sessions, repos.Submissions, repos.People, queue.New(), lifecycle.New(repos.Sessions), nil, nil, nil,
		&submissionstate.Service{}, &promptstate.MutexRegistry{}, q.execute, nil, nil, func(context.Context, string) (bool, error) { return false, nil })
	b := &serveBuilder{startup: startupBootstrap{ctx: ctx}, storage: persistence.Runtime{Database: database, Sessions: repos}, sessions: &sessions.Runtime{Manager: &session.Host{Submissions: subs}}}
	wg := new(sync.WaitGroup)
	tracker := &standingDispatchTracker{}
	callbacks := watch.StandingCallbacks{
		ProjectDefaults:    func(context.Context, []string) (string, string, string) { return "default", "mock:priced", "UTC" },
		ModelPriceCheck:    func(context.Context, string, string) (bool, error) { return true, nil },
		SessionTargetCheck: func(context.Context, string, string) (bool, bool, error) { return true, false, nil },
		RunDispatcher: func(dCtx context.Context, sw watch.StandingWatch, run watch.WatchRun, text string) (watch.StandingRunDispatchOutcome, error) {
			return dispatchStandingWatchRun(b, dCtx, wg, engine, tracker, sw, run, text)
		},
	}
	engine.SetCallbacks(callbacks)
	return q, wg, callbacks
}

func TestAC04StandingWatchAdmissionConcurrentReopenAndDeletion(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "qualification.db")
	database := testdbfixture.OpenPath(t, path)
	root := t.TempDir()
	project := testdbseed.DefaultProjectID
	testdbseed.InsertProjectRootWithID(t, database, project, "reports", root)
	testdbseed.InsertSession(t, database, "proposer", project)
	actor := testdbseed.OwnerID(t, database)
	owner := watch.SessionOwner("proposer")
	owner.ProjectID = project
	clock := testutil.NewFakeClock(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock, watch.ProjectRootAuthority(database))
	engine := ws.Standing()
	auth, err := watch.ProjectAuthority(ctx, database, project)
	testutil.FailErr(t, "root grants", err)
	exerciseWatchTransitions(t, ws, owner, auth, root)

	q, wg, callbacks := qualificationHost(ctx, database, engine)
	proposal, err := ws.Register(ctx, watch.RegisterRequest{Owner: owner, Authority: auth, Repeat: true, Delivery: watch.DeliveryCollect, Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: 3600000}}, Standing: &watch.StandingDraft{Name: "Reports", Prompt: "Summarize reports."}})
	testutil.FailErr(t, "register proposal", err)
	limit := 1.0
	kept, receipt, err := engine.KeepAgentWatch(ctx, actor, owner.SessionID, proposal.Handle, watch.StandingWatchInput{RunSpendLimitUSD: &limit}, 0)
	if err != nil || receipt.StandingWatchID != kept.WatchID || receipt.Outcome != watch.OutcomeKept {
		t.Fatalf("keep %+v: %v", receipt, err)
	}
	sw, err := engine.Get(ctx, project, kept.WatchID)
	if err != nil || sw.RunSpendLimitUSD != limit || sw.Target.Kind != "new_chat" {
		t.Fatalf("persisted settings %+v: %v", sw, err)
	}
	var chat string
	exerciseChat := func(reuse bool) {
		t.Helper()
		q.release = make(chan struct{})
		run, err := engine.RunNow(ctx, actor, project, sw.WatchID, sw.Revision)
		testutil.FailErr(t, "admit", err)
		finished := make(chan struct{})
		go func() { wg.Wait(); close(finished) }()
		release := sync.OnceFunc(func() { close(q.release); <-finished })
		defer release()
		var checkpoint string
		select {
		case checkpoint = <-q.arrived:
		case <-finished:
			t.Fatalf("dispatch ended before checkpoint %+v", run)
		}
		if run.SessionID == "" || reuse && run.SessionID != chat {
			t.Fatalf("wrong chat %+v", run)
		}
		chat = run.SessionID
		// Keep the admitted executor suspended while a new store opens the durable checkpoint.
		reopened := testdbfixture.OpenPath(t, path)
		recovered := watch.NewStore(reopened, clock, watch.ProjectRootAuthority(reopened))
		recovered.Standing().SetCallbacks(callbacks)
		testutil.FailErr(t, "recover checkpoint", recovered.Recover(ctx))
		var status string
		testutil.FailErr(t, "check admitted submission", reopened.QueryRowContext(ctx, `SELECT r.status FROM watch_runs r JOIN prompt_submissions p ON p.id=r.run_id AND p.session_id=r.session_id
 WHERE r.run_id=? AND r.checkpoint_id=? AND p.status='running' AND r.billing_start_ns IS NOT NULL`, run.RunID, checkpoint).Scan(&status))
		if status != string(watch.RunWaitingForOwner) {
			t.Fatalf("recovered state %s", status)
		}
		var next watch.StandingWatch
		var obsolete watch.WatchRun
		if !reuse {
			next, err = engine.Create(ctx, actor, watch.StandingWatchInput{ProjectID: project, Name: "Follow up", Prompt: "Check changes.", Conditions: kept.Conditions, Target: &watch.StandingTarget{Kind: "existing_chat", SessionID: chat}, RunSpendLimitUSD: &limit})
			testutil.FailErr(t, "reuse run chat", err)

			obsolete, err = engine.RunNow(ctx, actor, project, next.WatchID, next.Revision)
			if err != nil || obsolete.Status != watch.RunPending && obsolete.Status != watch.RunQueued {
				t.Fatalf("target contention %+v: %v", obsolete, err)
			}
			prompt := "Read the updated report."
			next, err = engine.Update(ctx, actor, project, next.WatchID, next.Revision, watch.StandingWatchPatch{Prompt: &prompt})
			testutil.FailErr(t, "replace waiting generation", err)
		}
		testutil.FailErr(t, "delete during admission", engine.Delete(ctx, actor, project, sw.WatchID, sw.Revision))
		if !reuse {
			prov, found, exists, err := engine.LookupChatProvenance(ctx, chat)
			if err != nil || !found || exists || prov.RunID != run.RunID {
				t.Fatalf("deleted provenance %+v: %v", prov, err)
			}
		}
		_, err = reopened.ExecContext(ctx, "UPDATE checkpoints SET status='approved' WHERE id=?", checkpoint)
		testutil.FailErr(t, "resolve checkpoint", err)
		release()
		var charges int
		var spend int64
		testutil.FailErr(t, "inspect settled costs", reopened.QueryRowContext(ctx, `SELECT r.status,COUNT(c.call_id),COALESCE(SUM(c.estimated_nano_usd),0)
 FROM watch_runs r LEFT JOIN watch_run_charges c ON r.run_id=c.run_id WHERE r.run_id=? GROUP BY r.run_id`, run.RunID).Scan(&status, &charges, &spend))
		if status != string(watch.RunCompleted) || charges != 1 || spend != 1_000_000_000 {
			t.Fatalf("run %s status %s charges %d cost %d", run.RunID, status, charges, spend)
		}
		if !reuse {
			var stale bool
			testutil.FailErr(t, "inspect retired execution", reopened.QueryRowContext(ctx, `SELECT status='canceled' AND started_at IS NULL AND NOT EXISTS(SELECT 1 FROM prompt_submissions p WHERE p.id=watch_runs.run_id) FROM watch_runs WHERE run_id=?`, obsolete.RunID).Scan(&stale))
			if !stale {
				t.Fatalf("obsolete execution admitted %s", obsolete.RunID)
			}
			sw = next
		}
	}
	exerciseChat(false)
	exerciseChat(true)
}

// A host-initiated turn without a surviving executor cannot replay. Close the
// database at the wait barrier so the old executor cannot persist a result.
func TestAC04StandingWatchColdRestartAtCheckpoint(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "interrupted.db")
	database := testdbfixture.OpenPath(t, path)
	project := testdbseed.DefaultProjectID
	testdbseed.InsertProjectRoot(t, database, project, t.TempDir())
	actor := testdbseed.OwnerID(t, database)
	clock := testutil.NewFakeClock(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	engine := watch.NewStore(database, clock, watch.ProjectRootAuthority(database)).Standing()
	q, wg, callbacks := qualificationHost(ctx, database, engine)
	q.chargeBeforeWait = true
	q.release = make(chan struct{})
	limit := 1.0
	sw, err := engine.Create(ctx, actor, watch.StandingWatchInput{ProjectID: project, Name: "Cold restart", Prompt: "Check status.", Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 60}}, RunSpendLimitUSD: &limit})
	testutil.FailErr(t, "create", err)
	run, err := engine.RunNow(ctx, actor, project, sw.WatchID, sw.Revision)
	testutil.FailErr(t, "dispatch", err)
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	retire := sync.OnceFunc(func() { close(q.release); <-finished })
	defer retire()
	var checkpoint string
	select {
	case checkpoint = <-q.arrived:
	case <-finished:
		t.Fatalf("execution stopped before checkpoint %+v", run)
	}
	testutil.FailErr(t, "close original", database.Close())
	retire()
	dispatches := 0
	callbacks.RunDispatcher = func(context.Context, watch.StandingWatch, watch.WatchRun, string) (watch.StandingRunDispatchOutcome, error) {
		dispatches++
		return watch.StandingRunDispatchOutcome{}, errors.New("interrupted turn replayed")
	}
	for range 2 {
		current := testdbfixture.OpenPath(t, path)
		repos := sessionstore.NewSQL(current)
		queued, err := repos.Submissions.RecoverPromptSubmissions(ctx)
		if err != nil || len(queued) > 0 {
			t.Fatalf("queued after restart %v: %v", queued, err)
		}
		resumed := watch.NewStore(current, clock, watch.ProjectRootAuthority(current))
		resumed.Standing().SetCallbacks(callbacks)
		testutil.FailErr(t, "recover standing", resumed.Recover(ctx))
		var status, submission string
		var count, spent, occupied int64
		testutil.FailErr(t, "read interrupted execution", current.QueryRowContext(ctx, `SELECT r.status,p.status,COUNT(c.call_id),SUM(c.estimated_nano_usd),
 (SELECT COUNT(*) FROM watch_runs WHERE project_id=? AND (reserved_at IS NOT NULL OR status IN ('running','waiting_for_owner')))
 FROM watch_runs r JOIN prompt_submissions p ON p.id=r.run_id JOIN watch_run_charges c ON c.run_id=r.run_id
 WHERE r.run_id=? AND r.session_id=? AND EXISTS(SELECT 1 FROM checkpoints WHERE id=? AND session_id=r.session_id)
 GROUP BY r.run_id`, project, run.RunID, run.SessionID, checkpoint).Scan(&status, &submission, &count, &spent, &occupied))
		if dispatches != 0 || status != string(watch.RunCanceled) || submission != "interrupted" || count != 1 || spent != 1_000_000_000 || occupied != 0 {
			t.Fatalf("replay %d run %s submission %s charges %d cost %d occupied %d", dispatches, status, submission, count, spent, occupied)
		}
		testutil.FailErr(t, "close recovered store", current.Close())
	}
}
