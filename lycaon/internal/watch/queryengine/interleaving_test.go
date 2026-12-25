package queryengine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testutil"
)

// hostStopped unwinds the engine at the step where the host stops.
type hostStopped struct{}

// journey is one subscription on a source that is written, and on a host that
// stops, at chosen steps. The source and the database outlive the host; the
// engine, the arbiter and the counter of a store in memory do not.
type journey struct {
	t        *testing.T
	database *db.Store
	mode     sqlshape.Mode
	contract sqlshape.SourceContract

	// writes says before which steps the source gains a row, and onlyRegistering
	// that it does so only until the registration has returned.
	writes          func(step int) bool
	onlyRegistering bool
	stopAt          int
	// onStep runs before each named step.
	onStep func(name string)

	// visibility is what the reader may see now.
	visibility string
	// hidden keeps the rows from the reader until its view widens.
	hidden     bool
	incomplete bool
	refuses    bool
	// wide is the size of a second column.
	wide int
	// kept leaves the fires unread.
	kept bool
	// since says where a watch for occurrences starts.
	since sqlshape.Since
	// repeats makes a condition tell again each time it starts to hold.
	repeats bool
	// elapsed also meets the condition once this much time passed since the last
	// fire, and timeOnly leaves the source out of it.
	elapsed  time.Duration
	timeOnly bool

	step    int
	names   []string
	rows    int   // durable rows of the source, numbered from 1
	counter int64 // revision of the source
	boots   int
	clock   *manualClock

	engine  *Engine
	arbiter *SQLDeliveryArbiter

	registering, registered bool
	// atStart is what the source held when the registration began and atReturn
	// when it returned.
	atStart, atReturn int
	told              []int
	fires             []DeliveryEnvelope
	reasons           []DeliveryReason
}

// at is one step that a write or a stop can precede.
func (j *journey) at(name string) {
	j.step++
	j.names = append(j.names, name)
	if j.onStep != nil {
		j.onStep(name)
	}
	if j.writes != nil && j.writes(j.step) && (j.registering || !j.onlyRegistering) {
		j.write()
	}
	if j.step == j.stopAt {
		panic(hostStopped{})
	}
}

// write commits one row and then gives the host's hint.
func (j *journey) write() {
	j.rows++
	j.advance()
}

func (j *journey) advance() {
	j.counter++
	kind, key := AdvanceData, StoreKey{Store: "main", Table: "source"}
	if j.contract == sqlshape.ContractObserved {
		kind, key = AdvanceObserved, StoreKey{Store: "source"}
	}
	j.engine.SignalAdvance(AdvanceEvent{Kind: kind, Store: key, Revision: j.counter})
}

// empty takes every row away.
func (j *journey) empty() {
	j.rows = 0
	j.advance()
}

func (j *journey) input() sqlshape.RevisionInput {
	if j.contract == sqlshape.ContractObserved {
		return sqlshape.RevisionInput{Store: "source", Contract: j.contract}
	}
	return sqlshape.RevisionInput{Store: "main", Table: "source", Contract: j.contract}
}

func (j *journey) position() PositionVector {
	in := j.input()
	return PositionVector{Entries: map[StoreKey]int64{{Database: in.Database, Store: in.Store, Table: in.Table}: j.counter}}
}

func (j *journey) boot() {
	j.t.Helper()
	j.boots++
	if j.contract == sqlshape.ContractObserved {
		// A new host counts what it observes from the start.
		j.counter = 1
	}
	relation := sqlshape.RelationSpec{
		Name: "source", Watchable: true, Kind: sqlshape.RelationState, RevisionScope: sqlshape.ScopeSession,
		Columns: []string{"id"}, RevisionInputs: []sqlshape.RevisionInput{j.input()},
		Keys: []sqlshape.KeySpec{{Columns: []string{"id"}, Stability: sqlshape.KeyStable, Disclosure: sqlshape.KeyDisclosureRetained}},
	}
	if j.mode == sqlshape.ModeOccurrence {
		relation.Kind, relation.OccurrenceKey, relation.EpochColumn = sqlshape.RelationOccurrence, "seq", "epoch"
		relation.Columns, relation.Keys = []string{"seq", "epoch"}, nil
	}
	elapsed := sqlshape.RelationSpec{
		Name: "elapsed", Watchable: true, Kind: sqlshape.RelationState, RevisionScope: sqlshape.ScopeSession, SubscriptionScoped: true,
		Columns: []string{"ms"}, ClockColumns: []sqlshape.ClockColumnSpec{{Column: "ms", Clock: sqlshape.ClockWall}},
	}
	retained := NewSQLRetainedBodyStore(j.database, nil, nil)
	j.arbiter = NewSQLDeliveryArbiter(j.database, retained, nil)
	j.engine = NewEngine(Config{
		BootID: fmt.Sprint("boot-", j.boots), Clock: j.clock, KeyProvider: staticKeyProvider{key: []byte("k")},
		Catalog:   &mockCatalog{rels: map[string]sqlshape.RelationSpec{"source": relation, "elapsed": elapsed}},
		Store:     steppedStore{NewSQLStoreWithRetained(j.database, retained), j},
		Arbiter:   steppedArbiter{j},
		Evaluator: steppedEvaluator{j},
		LiveRouteResolver: func(context.Context, *Subscription) (RouteContext, error) {
			return j.route(), nil
		},
	})
	_, err := j.engine.RestoreFromStore(j.t.Context())
	testutil.FailErr(j.t, "restore", err)
}

// steppedEvaluator reads the source as the application does: the revision
// before the rows, and valid only while the revision stands or can only have
// added later rows.
type steppedEvaluator struct{ j *journey }

func (e steppedEvaluator) Authorize(context.Context, RouteContext, sqlshape.AnalyzeRequest) (sqlshape.AuthorizerFacts, error) {
	columns := []string{"id"}
	if e.j.mode == sqlshape.ModeOccurrence {
		columns = []string{"seq", "epoch"}
	}
	facts := sqlshape.AuthorizerFacts{Compiled: true}
	if e.j.elapsed > 0 {
		facts.Reads = append(facts.Reads, sqlshape.AuthorizerRead{Schema: "main", Relation: "elapsed", Column: "ms"})
	}
	if e.j.timeOnly {
		return facts, nil
	}
	for _, column := range columns {
		facts.Reads = append(facts.Reads, sqlshape.AuthorizerRead{Schema: "main", Relation: "source", Column: column})
	}
	return facts, nil
}

func (e steppedEvaluator) OpenWatermark(context.Context, RouteContext, sqlshape.AnalyzeRequest, *sqlshape.Analysis) (WatermarkSource, error) {
	return e, nil
}

func (e steppedEvaluator) Read(context.Context) (PositionVector, OccurrenceWatermark, error) {
	return e.j.position(), OccurrenceWatermark{Epoch: "epoch", LatestSeq: int64(e.j.rows), OldestRetainedSeq: 1}, nil
}

func (steppedEvaluator) Close() error { return nil }

func (e steppedEvaluator) Evaluate(_ context.Context, route RouteContext, sub *Subscription) (EvalSnapshot, error) {
	e.j.at("read the revision")
	snap := EvalSnapshot{VisibilityFingerprint: route.VisibilityFingerprint, Columns: []string{"id"}, Complete: !e.j.incomplete, Position: e.j.position(), WallClock: e.j.clock.Now()}
	after, owed := sub.OccurrencesToRead("epoch")
	latest := int64(e.j.rows)
	e.j.at("read the rows")
	for id := 1; id <= e.j.rows && !e.j.hidden; id++ {
		row := Row{Values: []sqlshape.ParamValue{sqlshape.IntParam(int64(id))}, Persistable: true}
		if e.j.wide > 0 {
			row.Values = append(row.Values, sqlshape.TextParam(strings.Repeat("x", e.j.wide)))
		}
		if e.j.mode == sqlshape.ModeOccurrence {
			if seq := int64(id); seq <= after && !slices.Contains(owed, seq) {
				continue
			}
			if len(snap.Rows) == OccurrencePageSize {
				snap.HasMorePages = true
				break
			}
			row.OccurrenceSeq, row.OccurrenceEpoch = int64(id), "epoch"
		}
		snap.Rows = append(snap.Rows, row)
	}
	if e.j.elapsed > 0 && e.j.clock.Now().Sub(sub.AnchorTime) >= e.j.elapsed {
		snap.Rows = append(snap.Rows, Row{Values: []sqlshape.ParamValue{sqlshape.IntParam(e.j.elapsed.Milliseconds())}, Persistable: true})
	}
	if e.j.mode == sqlshape.ModeOccurrence {
		snap.OnlyLaterRows = true
		snap.OccurrenceEpoch, snap.OldestRetainedSeq, snap.LatestOccurrenceSeq = "epoch", 1, latest
	}
	return snap, nil
}

func (e steppedEvaluator) ValidateBasis(_ context.Context, _ RouteContext, snap EvalSnapshot) (bool, error) {
	e.j.at("validate")
	if snap.VisibilityFingerprint != e.j.route().VisibilityFingerprint {
		return false, nil
	}
	valid := snap.OnlyLaterRows || snap.Position.AtLeast(e.j.position())
	e.j.at("validated")
	return valid, nil
}

func (steppedEvaluator) CheckKnownKeys(context.Context, RouteContext, sqlshape.AnalyzeRequest, *sqlshape.Analysis) (map[string]bool, error) {
	return nil, nil
}

type steppedStore struct {
	*SQLStore
	j *journey
}

func (s steppedStore) RegisterAtomic(ctx context.Context, sub *Subscription, owed []DeliveryEnvelope) error {
	s.j.at("save the registration")
	err := s.SQLStore.RegisterAtomic(ctx, sub, owed)
	s.j.at("publish the registration")
	return err
}

func (s steppedStore) CommitEvaluationAtomic(ctx context.Context, sub *Subscription, pending []DeliveryEnvelope, settles EvaluationSettles) error {
	s.j.at("save the evaluation")
	err := s.SQLStore.CommitEvaluationAtomic(ctx, sub, pending, settles)
	s.j.at("publish the evaluation")
	return err
}

func (s steppedStore) Unread(ctx context.Context, sessionID, watchID string) (int64, bool, error) {
	unread, held, err := s.SQLStore.Unread(ctx, sessionID, watchID)
	s.j.at("counted the unread rows")
	return unread, held, err
}

type steppedArbiter struct{ j *journey }

func (a steppedArbiter) OnRelease(released func(string)) { a.j.arbiter.OnRelease(released) }

func (a steppedArbiter) TakeBack(id string) bool { return a.j.arbiter.TakeBack(id) }

func (a steppedArbiter) ForgetWithdrawn(ctx context.Context, watchID string) {
	a.j.arbiter.ForgetWithdrawn(ctx, watchID)
}

func (a steppedArbiter) LookAgain(handle string) { a.j.arbiter.LookAgain(handle) }

func (a steppedArbiter) Present(ctx context.Context, id string, env DeliveryEnvelope) error {
	a.j.at("offer the fire")
	if a.j.refuses {
		return errors.New("reader unavailable")
	}
	err := a.j.arbiter.Present(ctx, id, env)
	a.j.at("settle the fire")
	return err
}

const journeyWatch = "journey"

func (j *journey) route() RouteContext {
	return RouteContext{ProjectID: "p", SessionID: "s", OwnerID: "o", VisibilityFingerprint: "v" + j.visibility}
}

// register starts the subscription, again when its source did not settle.
func (j *journey) register() {
	j.registering = true
	for !j.registered {
		j.at("register")
		j.atStart = j.rows
		in := RegisterInput{
			WatchID: journeyWatch, Handle: "w_journey", Route: j.route(), Repeat: j.repeats || j.mode != sqlshape.ModeSatisfied,
			Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM source", Mode: j.mode},
		}
		switch j.mode {
		case sqlshape.ModeChange:
			in.Request.On, in.Request.Keys = []sqlshape.Transition{sqlshape.TransitionAdded}, []string{"id"}
		case sqlshape.ModeOccurrence:
			in.Request.SQL, in.Request.Since = "SELECT seq, epoch FROM source", j.since
		case sqlshape.ModeSatisfied:
		}
		if j.elapsed > 0 {
			in.Request.SQL = fmt.Sprintf("SELECT ms FROM elapsed WHERE ms >= %d", j.elapsed.Milliseconds())
			if !j.timeOnly {
				in.Request.SQL = "SELECT id FROM source UNION ALL " + in.Request.SQL
			}
		}
		_, refusal, err := j.engine.Register(j.t.Context(), in)
		testutil.FailErr(j.t, "register", err)
		if refusal != nil && refusal.Reason != sqlshape.RefusalUnsettledInputs {
			j.t.Fatalf("register: %v", refusal)
		}
		j.registered = refusal == nil
	}
	j.registering = false
	j.atReturn = j.rows
}

// settle runs the engine until it waits for an advance, and takes its fires.
func (j *journey) settle() {
	for {
		runUntilIdle(j.t, j.engine, j.clock)
		before := j.counter
		if j.kept || !j.take() && j.counter == before {
			return
		}
	}
}

// take shows the oldest fire in a message, and reports whether there may be more.
func (j *journey) take() bool {
	j.at("take a fire")
	fire, ok, err := j.arbiter.Reserve(j.t.Context(), "w_journey", j.route())
	if errors.Is(err, ErrVisibilityChanged) {
		testutil.FailErr(j.t, "reconsider", j.engine.ReconsiderFires(j.t.Context(), j.route(), "w_journey"))
		return true
	}
	testutil.FailErr(j.t, "reserve", err)
	if !ok {
		return false
	}
	j.at("store the message")
	tx, err := j.database.BeginTx(j.t.Context(), nil)
	testutil.FailErr(j.t, "begin message", err)
	testutil.FailErr(j.t, "close the fire", db.CloseShownFiresTx(j.t.Context(), tx, "s", "message", []string{fire.ID}, j.clock.Now()))
	testutil.FailErr(j.t, "commit message", tx.Commit())
	j.reasons = append(j.reasons, fire.Envelope.Reason)
	j.fires = append(j.fires, fire.Envelope)
	for _, row := range fire.Envelope.Rows {
		j.told = append(j.told, int(row.Values[0].Int64))
	}
	j.at("release the fire")
	fire.Release()
	return true
}

// run takes the whole journey and starts the host again when it stops. A host
// that stops before it answered the registration has told nobody of it.
func (j *journey) run() {
	j.boot()
	stopped := func(part func()) (stop bool) {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(hostStopped); !ok {
					panic(r)
				}
				stop = true
			}
		}()
		part()
		return false
	}
	for _, part := range []func(){
		j.register,
		j.settle,
		func() { j.at("between"); j.write() },
		j.settle,
		// Whatever came last is read once more.
		j.settle,
	} {
		if stopped(part) {
			if !j.registered {
				return
			}
			// The host stops once, so nothing interrupts this.
			j.boot()
			j.settle()
		}
	}
}

func (j *journey) check() {
	t := j.t
	t.Helper()
	if j.mode == sqlshape.ModeSatisfied {
		// A host that stopped before the only write leaves a condition unmet.
		if want := min(j.rows, 1); len(j.fires) != want {
			t.Errorf("a condition that %d rows meet was told %d times", j.rows, len(j.fires))
		}
		return
	}
	for id := j.atStart + 1; id <= j.rows; id++ {
		told := 0
		for _, seen := range j.told {
			if seen == id {
				told++
			}
		}
		// A change during the registration may be part of its first answer.
		inFirstAnswer := j.mode == sqlshape.ModeChange && id <= j.atReturn
		if told > 1 || told == 0 && !inFirstAnswer {
			t.Errorf("row %d was told %d times; %d rows at the start of the registration, %d when it returned", id, told, j.atStart, j.atReturn)
		}
	}
	if slices.ContainsFunc(j.told, func(id int) bool { return id <= j.atStart }) {
		t.Errorf("told %v, of which %d rows are older than the registration", j.told, j.atStart)
	}
}

// checkOwed compares what the session is still owed with what it read: every
// fire was owed once, and reading it settled that.
func (j *journey) checkOwed() {
	var owed, open int
	testutil.FailErr(j.t, "count owed fires", j.database.QueryRowContext(j.t.Context(),
		`SELECT count(*), count(*) FILTER (WHERE closed_at IS NULL) FROM owed_results WHERE kind = 'watch_fire'`).Scan(&owed, &open))
	if open != 0 || owed != len(j.fires) {
		j.t.Errorf("the session was owed %d fires, %d of them still, and read %d", owed, open, len(j.fires))
	}
}

// Every change after the answer of a registration is told, and told once,
// wherever a write or a stop of the host falls between two steps.
func TestAChangeIsToldOnceWhereverWritesAndRestartsFall(t *testing.T) {
	database := openQueryEngineTestDB(t)
	run := func(t *testing.T, j *journey) {
		t.Helper()
		j.t, j.database = t, database
		j.clock = &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
		if _, err := database.ExecContext(t.Context(), `DELETE FROM watch_query_subscriptions`); err != nil {
			testutil.FailErr(t, "reset", err)
		}
		_, err := database.ExecContext(t.Context(), `DELETE FROM owed_results`)
		testutil.FailErr(t, "reset owed results", err)
		j.run()
	}
	for _, source := range []struct {
		mode     sqlshape.Mode
		contract sqlshape.SourceContract
	}{
		{sqlshape.ModeSatisfied, sqlshape.ContractTransactional},
		{sqlshape.ModeSatisfied, sqlshape.ContractObserved},
		{sqlshape.ModeChange, sqlshape.ContractTransactional},
		{sqlshape.ModeChange, sqlshape.ContractObserved},
		{sqlshape.ModeOccurrence, sqlshape.ContractTransactional},
	} {
		t.Run(fmt.Sprintf("%s/%s", source.mode, source.contract), func(t *testing.T) {
			// The longest burst outlasts every attempt of one registration. Later
			// it would rightly end the watch, so it stops with the registration.
			for _, burst := range []int{1, 3, 20} {
				for first := 1; ; first++ {
					writes := func(step int) bool { return step >= first && step < first+burst }
					whole := &journey{mode: source.mode, contract: source.contract, writes: writes, onlyRegistering: burst > 3}
					run(t, whole)
					whole.check()
					whole.checkOwed()
					for stop := 1; stop <= whole.step; stop++ {
						j := &journey{mode: source.mode, contract: source.contract, writes: writes, onlyRegistering: burst > 3, stopAt: stop}
						run(t, j)
						if j.registered {
							j.check()
							j.checkOwed()
						}
						if t.Failed() {
							t.Fatalf("%d writes from step %d, host stopped at step %d (%s): %v", burst, first, stop, j.names[stop-1], j.names)
						}
					}
					if t.Failed() {
						t.Fatalf("%d writes from step %d: %v", burst, first, whole.names)
					}
					if first > whole.step {
						break
					}
				}
			}
		})
	}
}

// A watch that is paused, or whose source cannot be read in full, tells what it
// missed when that is over, and tells it once, whichever steps lie between.
func TestAnInterruptedWatchTellsWhatItMissedOnce(t *testing.T) {
	database := openQueryEngineTestDB(t)
	for _, interruption := range []struct {
		name       string
		begin, end func(*journey)
	}{
		{"paused", func(j *journey) {
			testutil.FailErr(j.t, "pause", j.engine.PauseForRoute(j.t.Context(), j.route(), "w_journey"))
		}, func(j *journey) {
			testutil.FailErr(j.t, "resume", j.engine.ResumeForRoute(j.t.Context(), j.route(), "w_journey"))
		}},
		{"incomplete", func(j *journey) {
			j.incomplete = true
			j.advance()
		}, func(j *journey) {
			j.incomplete = false
			j.advance()
		}},
	} {
		for _, mode := range []sqlshape.Mode{sqlshape.ModeSatisfied, sqlshape.ModeChange, sqlshape.ModeOccurrence} {
			run := func(t *testing.T, first, last int) (*journey, int) {
				t.Helper()
				for _, statement := range []string{`DELETE FROM watch_query_subscriptions`, `DELETE FROM owed_results`} {
					_, err := database.ExecContext(t.Context(), statement)
					testutil.FailErr(t, "reset", err)
				}
				j := &journey{t: t, database: database, mode: mode, contract: sqlshape.ContractTransactional, repeats: true}
				j.clock = &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
				interrupted := false
				j.boot()
				j.register()
				registering := j.step
				j.onStep = func(string) {
					switch j.step - registering {
					case first:
						interrupted = true
						interruption.begin(j)
						j.write()
					case last:
						interrupted = false
						interruption.end(j)
					}
				}
				j.settle()
				j.at("between")
				j.write()
				j.settle()
				j.at("after")
				steps := j.step - registering
				j.onStep = nil
				if interrupted {
					interruption.end(j)
				}
				j.settle()
				return j, steps
			}
			t.Run(fmt.Sprintf("%s/%s", interruption.name, mode), func(t *testing.T) {
				for first := 1; ; first++ {
					for last := first + 1; ; last++ {
						j, steps := run(t, first, last)
						if first > steps {
							return
						}
						j.check()
						j.checkOwed()
						if t.Failed() {
							t.Fatalf("interrupted from step %d to %d after the registration: %v", first, last, j.names)
						}
						if last > steps {
							break
						}
					}
				}
			})
		}
	}
}

// A wider view may hold the answer already. It is told once, wherever the view
// widens, although no data advances.
func TestAnAnswerThatAWiderViewShowsIsToldOnce(t *testing.T) {
	database := openQueryEngineTestDB(t)
	run := func(widen int) (*journey, int) {
		_, err := database.ExecContext(t.Context(), `DELETE FROM watch_query_subscriptions`)
		testutil.FailErr(t, "reset", err)
		j := &journey{t: t, database: database, mode: sqlshape.ModeSatisfied, contract: sqlshape.ContractTransactional, rows: 1, hidden: true}
		j.clock = &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
		j.onStep = func(string) {
			if j.step == widen {
				j.hidden, j.visibility = false, "wide"
				j.engine.ReconsiderVisibility(t.Context())
			}
		}
		j.boot()
		j.register()
		j.settle()
		j.at("between")
		j.settle()
		steps := j.step
		// The view may widen in the last step. The host goes on after it.
		j.onStep = nil
		j.settle()
		return j, steps
	}
	for widen := 1; ; widen++ {
		j, steps := run(widen)
		if widen > steps {
			return
		}
		if len(j.fires) != 1 || !slices.Equal(j.told, []int{1}) {
			t.Fatalf("view widens at step %d (%s): told %v in %v; %v", widen, j.names[widen-1], j.told, j.reasons, j.names)
		}
	}
}
