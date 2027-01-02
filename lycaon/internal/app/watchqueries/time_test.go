package watchqueries

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

// watchEngineFixture runs watches over the product's question and time readers
// with a clock the test moves.
type watchEngineFixture struct {
	*watchReadFixture
	engine *queryengine.Engine
	fired  []queryengine.DeliveryEnvelope
}

// bindQuestions binds the question and time readers to one snapshot. No worker
// works on by itself here, and nothing waits for a person.
func bindQuestions(store *db.Store) func(tools.ToolContext, *recordrelations.Reach, *recordrelations.Readers) {
	guards := questionrelations.GuardFacts{
		WorkerCycle: func(context.Context, *sql.Tx, string) (questionrelations.WorkerCycle, error) {
			return questionrelations.WorkerCycle{Idle: true}, nil
		},
		ResultCarriesOn:     func(context.Context, *sql.Tx, []string) (map[string]bool, error) { return map[string]bool{}, nil },
		HasPendingUserInput: func(context.Context, *sql.Tx, string) (bool, error) { return false, nil },
	}
	return func(_ tools.ToolContext, reach *recordrelations.Reach, readers *recordrelations.Readers) {
		questionrelations.BindReaders(readers, func(ctx context.Context, read func(questionrelations.ReaderContext) error) error {
			return db.InReadSnapshot(ctx, store, func(tx *sql.Tx) error {
				return read(questionrelations.ReaderContext{Tx: tx, Reach: *reach, Guards: guards, Clock: questionrelations.ClockFrom(ctx)})
			})
		})
	}
}

func newWatchEngineFixture(t *testing.T) *watchEngineFixture {
	t.Helper()
	f := &watchEngineFixture{watchReadFixture: newWatchReadFixture(t, noReaders, everyRecordKind()...)}
	kinds := map[recordrelations.Kind]bool{}
	for _, kind := range everyRecordKind() {
		kinds[kind] = true
	}
	bindQuestions(f.store)(f.tools, &recordrelations.Reach{
		Kinds: kinds, Topology: recordrelations.Topology{SessionID: f.route.SessionID, RootSessionID: f.route.SessionID},
	}, f.tools.Host.RecordReaders)
	f.engine = queryengine.NewEngine(queryengine.Config{
		Clock: f.clock, Catalog: f.catalog, Evaluator: f.evaluator, KeyProvider: &watchKeys{directory: t.TempDir()},
		Arbiter: f,
	})
	return f
}

func (f *watchEngineFixture) register(t *testing.T, in queryengine.RegisterInput) (queryengine.RegisterResult, *sqlshape.Refusal) {
	t.Helper()
	in.Route, in.Request.Database, in.Repeat = f.route, "$db/records.db", true
	in.Handle = "watch#" + in.WatchID
	result, refusal, err := f.engine.Register(t.Context(), in)
	testutil.FailErr(t, "register "+in.Request.SQL, err)
	return result, refusal
}

// stepTo moves the clock and runs everything that is due by then.
func (f *watchEngineFixture) stepTo(ctx context.Context, at time.Time) {
	f.clock.now = at
	for range 10 {
		next, ok := f.engine.NextStep()
		if !ok || next.After(at) {
			return
		}
		f.engine.StepDueDeadlines(ctx)
		var running sync.WaitGroup
		f.engine.StartEvaluations(ctx, &running)
		running.Wait()
	}
}

func (f *watchEngineFixture) dueAt(t *testing.T, watchID string) time.Time {
	t.Helper()
	sub, ok := f.engine.Subscription(watchID)
	if !ok || sub.DueAt == nil {
		t.Fatalf("%s has no due time: %+v", watchID, sub)
	}
	return *sub.DueAt
}

// A repeating calendar watch fires once at each instant its statement names,
// not before, across a change of the zone's offset. After downtime it reports
// the newest and says how many it missed.
func TestCalendarWatchFiresAtEachInstantItNames(t *testing.T) {
	const zone = "America/New_York"
	loc, err := time.LoadLocation(zone)
	testutil.FailErr(t, "zone", err)
	f := newWatchEngineFixture(t)
	start := f.clock.now
	var want []time.Time
	for day := range 12 {
		date := start.In(loc).AddDate(0, 0, day)
		for _, hour := range []int{2, 17} {
			if due := watch.ResolveLocalWallMinute(loc, date.Year(), date.Month(), date.Day(), hour, 30); due.After(start) {
				want = append(want, due)
			}
		}
	}
	_, refusal := f.register(t, queryengine.RegisterInput{WatchID: "calendar", Request: sqlshape.AnalyzeRequest{
		Mode: sqlshape.ModeOccurrence, SQL: "SELECT date, time, at FROM calendar WHERE time IN ('17:30', '02:30') AND zone = ?", Params: []sqlshape.ParamValue{sqlshape.TextParam(zone)},
	}})
	if refusal != nil || len(f.fired) != 0 {
		t.Fatalf("registration: refusal %v, deliveries %+v", refusal, f.fired)
	}
	const steady = 12
	for i, due := range want[:steady] {
		if at := f.dueAt(t, "calendar"); !at.Equal(due) {
			t.Fatalf("instant %d is due %v, want %v", i, at, due)
		}
		f.stepTo(t.Context(), due.Add(-time.Millisecond))
		early := len(f.fired)
		f.stepTo(t.Context(), due)
		if early != i || len(f.fired) != i+1 {
			t.Fatalf("instant %v: %d deliveries before it, %d at it, want %d and %d", due, early, len(f.fired), i, i+1)
		}
		if row := f.fired[i].Rows[0]; row.DueInstant == nil || !row.DueInstant.Equal(due) || f.fired[i].Missed != nil {
			t.Fatalf("delivery %d = %+v, want the row due %v", i, f.fired[i], due)
		}
	}
	missed := want[steady : steady+5]
	f.stepTo(t.Context(), missed[4].Add(time.Hour))
	last := f.fired[len(f.fired)-1]
	if len(f.fired) != steady+1 || !last.Rows[0].DueInstant.Equal(missed[4]) || last.Missed == nil || last.Missed.Count != 4 || !last.Missed.First.Equal(missed[0]) {
		t.Fatalf("after downtime: %d deliveries, last %+v", len(f.fired), last)
	}
}

// A calendar watch that no future minute can satisfy, or none before it
// expires, is refused when it is created.
func TestCalendarWatchThatIsNeverDueIsRefused(t *testing.T) {
	f := newWatchEngineFixture(t)
	for name, tc := range map[string]struct {
		where   string
		expires time.Duration
		refused bool
	}{
		"once a year":           {where: "time = '09:00' AND date = '2026-12-24'"},
		"no such date":          {where: "time = '09:00' AND date = '2026-02-30'", refused: true},
		"past date":             {where: "time = '09:00' AND date = '2026-03-05'", refused: true},
		"no such time":          {where: "time = '9 o''clock'", refused: true},
		"expires before it":     {where: "time = '09:00' AND zone = 'UTC'", expires: 2 * time.Hour, refused: true},
		"expires after its day": {where: "time = '09:00' AND zone = 'UTC'", expires: 24 * time.Hour},
	} {
		in := queryengine.RegisterInput{WatchID: name, Request: sqlshape.AnalyzeRequest{Mode: sqlshape.ModeOccurrence, SQL: "SELECT date FROM calendar WHERE " + tc.where}}
		if tc.expires > 0 {
			in.ExpiresAt = f.clock.now.Add(tc.expires)
		}
		_, refusal := f.register(t, in)
		if (refusal != nil) != tc.refused || refusal != nil && refusal.Reason != sqlshape.RefusalNeverDue {
			t.Errorf("%s: refusal %v, want never_due %v", name, refusal, tc.refused)
		}
	}
}

// Elapsed time counts from registration and again from each fire.
func TestElapsedWatchFiresAfterEachInterval(t *testing.T) {
	f := newWatchEngineFixture(t)
	start := f.clock.now
	_, refusal := f.register(t, queryengine.RegisterInput{WatchID: "elapsed", Request: sqlshape.AnalyzeRequest{SQL: "SELECT ms FROM elapsed WHERE ms >= 90000"}})
	if refusal != nil {
		t.Fatalf("refused: %v", refusal)
	}
	for i := 1; i <= 4; i++ {
		due := start.Add(time.Duration(i) * 90 * time.Second)
		f.stepTo(t.Context(), due.Add(-time.Millisecond))
		early := len(f.fired)
		f.stepTo(t.Context(), due)
		if early != i-1 || len(f.fired) != i {
			t.Fatalf("interval %d: %d deliveries before its end, %d at its end", i, early, len(f.fired))
		}
	}
}

// A task's running time wakes a watch without any change in the store.
func TestRunningTimeWakesAWatchOfOneTask(t *testing.T) {
	f := newWatchEngineFixture(t)
	job := f.seedWorker(t)
	_, err := f.store.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'running', started_at = ?1 WHERE id = ?2`, f.clock.now.Add(-10*time.Second).Format(time.RFC3339Nano), job)
	testutil.FailErr(t, "start worker", err)
	result, refusal := f.register(t, queryengine.RegisterInput{WatchID: "slow", Request: sqlshape.AnalyzeRequest{
		SQL: "SELECT id FROM tasks WHERE id = ? AND running_ms > 60000", Params: []sqlshape.ParamValue{sqlshape.TextParam(job)},
	}})
	if refusal != nil || !slices.Equal(result.Analysis.FixedKinds["tasks"], []string{"worker"}) {
		t.Fatalf("refusal %v, analysis %+v", refusal, result.Analysis)
	}
	due := f.clock.now.Add(50*time.Second + time.Millisecond)
	if at := f.dueAt(t, "slow"); !at.Equal(due) {
		t.Fatalf("due %v, want %v", at, due)
	}
	f.stepTo(t.Context(), due)
	if len(f.fired) != 1 || len(f.fired[0].Rows) != 1 {
		t.Fatalf("deliveries %+v", f.fired)
	}
	if _, refusal := f.register(t, queryengine.RegisterInput{WatchID: "none", Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM tasks WHERE id = 'absent'"}}); refusal == nil || refusal.Reason != sqlshape.RefusalTargetUnbound {
		t.Fatalf("watch of an absent task: %v", refusal)
	}
}

// A watch from the open occurrences delivers those still open and none that
// were settled, whatever else its statement asks.
func TestWatchFromOpenOccurrencesSkipsSettledOnes(t *testing.T) {
	f := newWatchEngineFixture(t)
	job := f.seedWorker(t)
	open := []string{"d-1", "d-4"}
	questions(t, f.store, func(tx *sql.Tx) error {
		for i := range 5 {
			if _, err := questionledgers.RecordDecisionOpenedTx(t.Context(), tx, questionledgers.DecisionOpenInput{
				DecisionID: fmt.Sprintf("d-%d", i), ParentSessionID: f.route.SessionID, ChildSessionID: "child-" + job, JobID: job, Question: "which?", Round: 1, CreatedAt: f.clock.now,
			}); err != nil {
				return err
			}
		}
		for settled, transition := range map[string]questionledgers.DecisionTransition{"d-0": questionledgers.DecisionAnswered, "d-2": questionledgers.DecisionCleared, "d-3": questionledgers.DecisionAnswered} {
			if err := questionledgers.RecordDecisionTransitionTx(t.Context(), tx, settled, transition, f.clock.now); err != nil {
				return err
			}
		}
		return nil
	})
	for where, want := range map[string][]string{
		"kind = 'decision_opened'":                            open,
		"kind = 'decision_opened' AND requirement_id = 'd-4'": {"d-4"},
		"kind = 'decision_opened' AND requirement_id = 'd-0'": nil,
	} {
		f.fired = nil
		_, refusal := f.register(t, queryengine.RegisterInput{WatchID: where, Request: sqlshape.AnalyzeRequest{
			Mode: sqlshape.ModeOccurrence, Since: sqlshape.SinceOpen, SQL: "SELECT requirement_id, seq, epoch FROM events WHERE " + where,
		}})
		if refusal != nil {
			t.Fatalf("%s refused: %v", where, refusal)
		}
		var got []string
		for _, env := range f.fired {
			for _, row := range env.Rows {
				got = append(got, row.Values[0].Text)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: delivered %v, want %v", where, got, want)
		}
	}
}

// seedWorker gives the session one worker job.
func (f *watchReadFixture) seedWorker(t *testing.T) string {
	t.Helper()
	return f.seedJob(t, "job")
}

func (f *watchReadFixture) seedJob(t *testing.T, job string) string {
	t.Helper()
	child := "child-" + job
	testdbseed.InsertChildSession(t, f.store, child, f.route.SessionID)
	testdbseed.InsertWorkerJob(t, f.store, job, child)
	_, err := f.store.ExecContext(t.Context(), `UPDATE worker_jobs SET project_id = ?1, parent_session_id = ?2 WHERE id = ?3`, f.route.ProjectID, f.route.SessionID, job)
	testutil.FailErr(t, "seed worker", err)
	testdbseed.InsertWorkerRound(t, f.store, job)
	return job
}

func (f *watchEngineFixture) Present(_ context.Context, _ string, env queryengine.DeliveryEnvelope) error {
	f.fired = append(f.fired, env)
	return nil
}

func (f *watchEngineFixture) Hold(context.Context, queryengine.DeliveryEnvelope) (func(), bool) {
	return func() {}, true
}
func (f *watchEngineFixture) ForgetWithdrawn(context.Context, string) {}
func (f *watchEngineFixture) LookAgain(string)                        {}
func (f *watchEngineFixture) OnRelease(func(string))                  {}

func questions(t *testing.T, store *db.Store, write func(*sql.Tx) error) {
	t.Helper()
	tx, err := store.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	defer func() { _ = tx.Rollback() }()
	testutil.FailErr(t, "write ledger", write(tx))
	testutil.FailErr(t, "commit", tx.Commit())
}

// Minutes that a clock change skips are due together, so a look may end between
// them. The next one goes on after the last one read.
func TestALookGoesOnInsideASkippedHour(t *testing.T) {
	f := newWatchEngineFixture(t)
	number := func(hour, minute int) int64 { return time.Date(2027, 3, 14, hour, minute, 0, 0, time.UTC).Unix() / 60 }
	f.clock.now = time.Date(2027, 3, 14, 7, 5, 0, 0, time.UTC)
	req := f.request("$db/records.db", "SELECT seq, epoch FROM calendar WHERE zone = 'America/New_York' AND time IN ('02:10', '02:20', '02:21', '02:40', '03:00', '03:05')")
	req.Mode = sqlshape.ModeOccurrence
	sub := f.subscription(t, req)
	sub.Occurrences.Epoch, sub.Occurrences.ExaminedThrough = "America/New_York", number(2, 20)
	snap, err := f.evaluator.Evaluate(t.Context(), f.route, sub)
	testutil.FailErr(t, "look", err)
	want := []int64{number(2, 21), number(2, 40), number(3, 0), number(3, 5)}
	if got := occurrenceNumbers(snap); !slices.Equal(got, want) {
		t.Fatalf("read %v, want %v", got, want)
	}
}

// A watch on worker_rounds wakes and fires when one of the tables its reader
// consults (such as wait_leases) advances.
func TestWatchFiresOnChangeInPreviouslyMissingTable(t *testing.T) {
	f := newWatchEngineFixture(t)
	var settled int64
	f.tools.Host.RecordReaders.WorkerRounds = func(context.Context, recordrelations.Request) ([]recordrelations.WorkerRoundsRow, []recordrelations.Incomplete, error) {
		return []recordrelations.WorkerRoundsRow{{
			WorkerId: "w-1",
			Round:    new(int64(1)),
			Seq:      new(int64(1)),
			Settled:  new(settled),
		}}, nil, nil
	}
	_, refusal := f.register(t, queryengine.RegisterInput{
		WatchID: "rounds-wait-lease",
		Request: sqlshape.AnalyzeRequest{
			Mode: sqlshape.ModeSatisfied,
			SQL:  "SELECT worker_id, round FROM worker_rounds WHERE settled = 1",
		},
	})
	if refusal != nil || len(f.fired) != 0 {
		t.Fatalf("registration: refusal %v, deliveries %+v", refusal, f.fired)
	}
	settled = 1
	drain := func() []db.WakeWorkRow {
		tx, err := f.store.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "begin wake drain", err)
		rows, err := db.DrainWakeWork(t.Context(), tx, 1000)
		testutil.FailErr(t, "drain wake work", err)
		testutil.FailErr(t, "commit wake drain", tx.Commit())
		return rows
	}
	drain()
	_, err := f.store.ExecContext(t.Context(), `INSERT INTO wait_leases (id, session_id, project_id, tool_call_id, profile_id, status, until_complete, conditions_json, created_at, updated_at)
		VALUES ('watched-wait-1', ?1, ?2, 'call', 'coordinator', 'armed', 1, '[]', '2026-12-23T11:00:00Z', '2026-12-23T11:00:00Z')`, f.route.SessionID, f.route.ProjectID)
	testutil.FailErr(t, "insert wait_leases row", err)
	for _, row := range drain() {
		f.engine.SignalHostAdvance(row)
	}
	var wg sync.WaitGroup
	f.engine.StartEvaluations(t.Context(), &wg)
	wg.Wait()
	if len(f.fired) != 1 {
		t.Fatalf("after wait_leases advance: %d deliveries, want 1", len(f.fired))
	}
}
