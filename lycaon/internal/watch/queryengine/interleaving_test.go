package queryengine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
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

	// writes says before which steps the source gains a row.
	writes func(step int) bool
	stopAt int
	// oneState reads the revision and the rows from one state of the source.
	oneState bool
	// onStep runs before each named step.
	onStep func(name string)

	// visibility is what the reader may see now.
	visibility string
	// hidden keeps the rows from the reader until its view widens.
	hidden bool
	// incomplete says that the source never tells whether it has more rows, and
	// failingLooks counts the next looks that find it unavailable.
	incomplete   bool
	failingLooks int
	refuses      bool
	// unstorable rows may not be written to disk.
	unstorable bool
	// fails makes the named step return an error.
	fails string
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

	step  int
	names []string
	// withheld counts how often in a row the reader was refused a fire of another
	// view.
	withheld int
	rows     int   // durable rows of the source, numbered from 1
	evicted  int   // the first of them that the source no longer keeps
	counter  int64 // revision of the source
	boots    int
	clock    *manualClock

	engine  *Engine
	arbiter *SQLDeliveryArbiter

	registered bool
	// atStart is what the source held when the registration began.
	atStart int
	// comparedWith is what the stored first answer of a watch for changes held, and
	// late says that the registration returned without one.
	compares, late bool
	comparedWith   int
	told           []int
	fires          []DeliveryEnvelope
	reasons        []DeliveryReason
}

// at is one step that a write or a stop can precede.
func (j *journey) at(name string) {
	j.step++
	j.names = append(j.names, name)
	if j.onStep != nil {
		j.onStep(name)
	}
	if j.writes != nil && j.writes(j.step) {
		j.write()
	}
	if j.step == j.stopAt {
		panic(hostStopped{})
	}
}

// failure is the error of the step that j.fails names.
func (j *journey) failure(name string) error {
	if j.fails != name {
		return nil
	}
	return errors.New("the step fails")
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
		kind, key = AdvanceObserved, StoreKey{Root: "root", Store: "source"}
	}
	j.engine.SignalAdvance(AdvanceEvent{Kind: kind, Store: key})
}

// empty takes every row away.
func (j *journey) empty() {
	j.rows = 0
	j.advance()
}

func (j *journey) input() sqlshape.RevisionInput {
	if j.contract == sqlshape.ContractObserved {
		return sqlshape.RevisionInput{Root: "root", Store: "source", Contract: j.contract}
	}
	return sqlshape.RevisionInput{Store: "main", Table: "source", Contract: j.contract}
}

func (j *journey) position() PositionVector {
	return PositionVector{Entries: map[StoreKey]int64{KeyOf(j.input()): j.counter}}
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
		Name: "elapsed", Watchable: true, Kind: sqlshape.RelationState, RevisionScope: sqlshape.ScopeSession,
		Columns: []string{"ms"}, ClockColumns: []sqlshape.ClockColumnSpec{{Column: "ms"}},
	}
	retained := NewSQLRetainedBodyStore(j.database, j.clock, unscreened)
	j.arbiter = NewSQLDeliveryArbiter(j.database, retained, nil)
	j.engine = NewEngine(Config{
		BootID: fmt.Sprint("boot-", j.boots), Clock: j.clock, KeyProvider: staticKeyProvider{key: []byte("k")},
		Catalog:   &mockCatalog{rels: map[string]sqlshape.RelationSpec{"source": relation, "elapsed": elapsed}},
		Store:     steppedStore{NewSQLStore(j.database, retained), j},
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
// before the rows, and valid only while the revision stands, unless both come
// from one state or a write can only have added later rows.
type steppedEvaluator struct{ j *journey }

func (e steppedEvaluator) Authorize(context.Context, RouteContext, sqlshape.AnalyzeRequest) (sqlshape.AuthorizerFacts, error) {
	columns := []string{"id"}
	if e.j.mode == sqlshape.ModeOccurrence {
		columns = []string{"seq", "epoch"}
	}
	facts := sqlshape.AuthorizerFacts{Compiled: true, Roots: map[string]string{"": "root"}}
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
	return e.j.position(), OccurrenceWatermark{Epoch: "epoch", LatestSeq: int64(e.j.rows), OldestRetainedSeq: int64(e.j.evicted) + 1}, nil
}

func (steppedEvaluator) Close() error { return nil }

func (e steppedEvaluator) Evaluate(_ context.Context, route RouteContext, sub *Subscription) (EvalSnapshot, error) {
	e.j.at("read the revision")
	snap := EvalSnapshot{VisibilityFingerprint: route.VisibilityFingerprint, Columns: []string{"id"}, Complete: !e.j.incomplete, RowsHold: sub.Analysis.RowsHold, Position: e.j.position(), WallClock: e.j.clock.Now()}
	if e.j.elapsed > 0 {
		snap.ClockValues = []ClockValue{{Relation: "elapsed", Column: "ms", Ms: snap.WallClock.Sub(sub.AnchorTime).Milliseconds()}}
	}
	after, owed := sub.OccurrencesToRead("epoch")
	rows := e.j.rows
	latest := int64(rows)
	e.j.at("read the rows")
	if !e.j.oneState {
		rows = e.j.rows
	}
	switch {
	case e.j.failingLooks > 0:
		e.j.failingLooks--
		snap.Complete, rows = false, 0
		snap.Gaps = []Gap{{Relation: "source", Reason: recordrelations.ReasonLedgerUnavailable}}
	case e.j.incomplete:
		snap.Gaps = []Gap{{Relation: "source", Reason: recordrelations.ReasonShallowHistory}}
	}
	for id := e.j.evicted + 1; id <= rows && !e.j.hidden; id++ {
		row := Row{Values: []sqlshape.ParamValue{sqlshape.IntParam(int64(id))}, Persistable: !e.j.unstorable}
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
	snap.Stands = e.j.oneState
	if e.j.mode == sqlshape.ModeOccurrence {
		snap.Stands = true
		snap.OccurrenceEpoch, snap.OldestRetainedSeq, snap.LatestOccurrenceSeq = "epoch", int64(e.j.evicted)+1, latest
	}
	return snap, e.j.failure("read the rows")
}

func (e steppedEvaluator) ValidateBasis(_ context.Context, _ RouteContext, snap EvalSnapshot) (bool, error) {
	e.j.at("validate")
	if snap.VisibilityFingerprint != e.j.route().VisibilityFingerprint {
		return false, nil
	}
	valid := snap.Stands || snap.Position.AtLeast(e.j.position())
	e.j.at("validated")
	return valid, e.j.failure("validate")
}

type steppedStore struct {
	*SQLStore
	j *journey
}

// compare notes the first answer that was stored.
func (j *journey) compare(sub *Subscription, err error) {
	if err == nil && !j.compares && sub.hasBaseline() {
		j.compares, j.comparedWith = true, len(sub.Baseline.Keyed)
	}
}

func (s steppedStore) RegisterAtomic(ctx context.Context, sub *Subscription, owed []DeliveryEnvelope, ended func() error) error {
	s.j.at("save the registration")
	err := s.SQLStore.RegisterAtomic(ctx, sub, owed, ended)
	s.j.compare(sub, err)
	s.j.at("publish the registration")
	return err
}

func (s steppedStore) CommitEvaluationAtomic(ctx context.Context, sub *Subscription, pending []DeliveryEnvelope, settles EvaluationSettles) error {
	s.j.at("save the evaluation")
	if err := s.j.failure("save the evaluation"); err != nil {
		return err
	}
	err := s.SQLStore.CommitEvaluationAtomic(ctx, sub, pending, settles)
	s.j.late = s.j.late || !s.j.compares
	s.j.compare(sub, err)
	s.j.at("publish the evaluation")
	return err
}

func (s steppedStore) ReplaceFireWithNotice(ctx context.Context, notice DeliveryEnvelope) error {
	s.j.at("replace the fire")
	return s.SQLStore.ReplaceFireWithNotice(ctx, notice)
}

func (s steppedStore) TakeBackPaused(ctx context.Context, sub *Subscription, notice DeliveryEnvelope, takenBack []string) error {
	s.j.at("take back the fires")
	return s.SQLStore.TakeBackPaused(ctx, sub, notice, takenBack)
}

func (s steppedStore) Unread(ctx context.Context, sessionID, watchID string) (int64, bool, error) {
	unread, held, err := s.SQLStore.Unread(ctx, sessionID, watchID)
	s.j.at("counted the unread rows")
	err = cmp.Or(err, s.j.failure("counted the unread rows"))
	return unread, held, err
}

type steppedArbiter struct{ j *journey }

func (a steppedArbiter) OnRelease(released func(string)) { a.j.arbiter.OnRelease(released) }

func (a steppedArbiter) Hold(ctx context.Context, env DeliveryEnvelope) (func(), bool) {
	return a.j.arbiter.Hold(ctx, env)
}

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

// register starts the subscription.
func (j *journey) register() {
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
	if refusal != nil {
		j.t.Fatalf("register: %v", refusal)
	}
	j.registered = true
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
		if j.withheld++; j.withheld > 10 {
			next, more := j.engine.NextStep()
			j.t.Fatalf("a fire of another view was neither shown nor replaced for the view %q; more work: %t at %s; last steps %v",
				j.visibility, more, next, j.names[max(0, len(j.names)-20):])
		}
		testutil.FailErr(j.t, "reconsider", j.engine.ReconsiderFires(j.t.Context(), j.route(), "w_journey"))
		return true
	}
	testutil.FailErr(j.t, "reserve", err)
	j.withheld = 0
	if !ok {
		return false
	}
	j.at("store the message")
	tx, err := j.database.BeginTx(j.t.Context(), nil)
	testutil.FailErr(j.t, "begin message", err)
	testutil.FailErr(j.t, "close the fire", owedresults.CloseShownTx(j.t.Context(), tx, "s", "message", []api.ShownEnd{owedresults.KindWatchFire.End(fire.ID)}))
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
		met := 0
		for _, reason := range j.reasons {
			if reason == DeliverySatisfied {
				met++
			}
		}
		if met != min(j.rows, 1) {
			t.Errorf("a condition that %d rows meet was told %d times", j.rows, met)
		}
		return
	}
	// A first answer that came late tells by one notice that something changed.
	notices := 0
	for _, fire := range j.fires {
		if fire.Reason == DeliveryFirstAnswer && fire.ChangesToldFrom != nil {
			notices++
		}
	}
	if changed := j.late && j.comparedWith > j.atStart; notices > 1 || changed && notices == 0 || !j.late && notices > 0 {
		t.Errorf("a first answer with %d rows after %d at the start (late %t) was told %d times", j.comparedWith, j.atStart, j.late, notices)
	}
	for id := j.atStart + 1; id <= j.rows; id++ {
		told := 0
		for _, seen := range j.told {
			if seen == id {
				told++
			}
		}
		inFirstAnswer := j.mode == sqlshape.ModeChange && id <= j.comparedWith
		if told > 1 || told == 0 && !inFirstAnswer {
			t.Errorf("row %d was told %d times; %d rows at the start of the registration, %d in the first answer", id, told, j.atStart, j.comparedWith)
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
		oneState bool
	}{
		{sqlshape.ModeSatisfied, sqlshape.ContractTransactional, true},
		{sqlshape.ModeSatisfied, sqlshape.ContractTransactional, false},
		{sqlshape.ModeSatisfied, sqlshape.ContractObserved, false},
		{sqlshape.ModeChange, sqlshape.ContractTransactional, true},
		{sqlshape.ModeChange, sqlshape.ContractTransactional, false},
		{sqlshape.ModeChange, sqlshape.ContractObserved, false},
		{sqlshape.ModeOccurrence, sqlshape.ContractTransactional, true},
	} {
		t.Run(fmt.Sprintf("%s/%s/one state %t", source.mode, source.contract, source.oneState), func(t *testing.T) {
			// The longest burst spoils several looks in a row.
			for _, burst := range []int{1, 3, 20} {
				for first := 1; ; first++ {
					writes := func(step int) bool { return step >= first && step < first+burst }
					whole := &journey{mode: source.mode, contract: source.contract, writes: writes, oneState: source.oneState}
					run(t, whole)
					whole.check()
					whole.checkOwed()
					for stop := 1; stop <= whole.step; stop++ {
						j := &journey{mode: source.mode, contract: source.contract, writes: writes, oneState: source.oneState, stopAt: stop}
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

// signalled reports whether a wait was woken since it was last asked.
func signalled(offers <-chan struct{}) bool {
	select {
	case <-offers:
		return true
	default:
		return false
	}
}

// A look under another view takes a fire back or leaves it as it was, whichever
// way it ends. A wait that asks at any step of it is not shown the fire, learns
// when it is free again, and then gets it with all of its rows.
func TestAFireIsWholeOrGoneHoweverALookEnds(t *testing.T) {
	ends := map[string]func(*journey){
		"it is stored":          func(*journey) {},
		"it is incomplete":      func(j *journey) { j.incomplete = true },
		"the source is away":    func(j *journey) { j.failingLooks = 1 },
		"the count fails":       func(j *journey) { j.fails = "counted the unread rows" },
		"the evaluation fails":  func(j *journey) { j.fails = "read the rows" },
		"the validation fails":  func(j *journey) { j.fails = "validate" },
		"the transaction fails": func(j *journey) { j.fails = "save the evaluation" },
	}
	for _, mode := range []sqlshape.Mode{sqlshape.ModeSatisfied, sqlshape.ModeChange, sqlshape.ModeOccurrence} {
		for _, unstorable := range []bool{false, true} {
			for end, prepare := range ends {
				t.Run(fmt.Sprintf("%s/unstorable=%t/%s", mode, unstorable, end), func(t *testing.T) {
					for n, reached := 1, true; reached; n++ {
						j := newJourney(t, mode)
						j.repeats, j.unstorable = true, unstorable
						j.register()
						j.write()
						j.engine.StepScheduler(t.Context())
						before := j.route()
						offers, cancel := j.arbiter.RegisterWaiter("w_journey")

						ask := func() (Fire, bool) {
							fire, ok, err := j.arbiter.Reserve(t.Context(), "w_journey", before)
							if !errors.Is(err, ErrVisibilityChanged) {
								testutil.FailErr(t, "ask for the fire", err)
							}
							return fire, ok
						}
						j.visibility = "-other"
						prepare(j)
						j.engine.ReconsiderVisibility(t.Context())
						was := j.during(n, func(step string) {
							fire, ok := ask()
							if !ok {
								return
							}
							// The notice that a stored look leaves belongs to every view.
							if fire.Envelope.Reason != DeliveryBasisChanged || len(fire.Envelope.Rows) != 0 {
								t.Fatalf("at %q a wait is shown %s with rows %+v, which the look may take back", step, fire.Envelope.Reason, fire.Envelope.Rows)
							}
							fire.Release()
						})
						j.engine.StepScheduler(t.Context())
						reached, j.onStep = was(), nil

						if end != "it is stored" && end != "it is incomplete" {
							if woken := signalled(offers); woken != reached {
								t.Fatalf("asked at step %d = %t, and the wait was woken = %t: %v", n, reached, woken, j.names)
							}
							fire, ok := ask()
							if !ok || len(fire.Envelope.Rows) != 1 || fire.Envelope.Rows[0].Values[0].Int64 != 1 {
								t.Fatalf("after a look that asked at step %d the wait gets %t with rows %+v", n, ok, fire.Envelope.Rows)
							}
							fire.Release()
						}
						cancel()

						j.fails, j.incomplete = "", false
						j.advance()
						j.runDue()
						// A changed view gives a watch for changes a new start.
						want := []int{1}
						if mode == sqlshape.ModeChange {
							want = nil
						}
						if !slices.Equal(j.told, want) {
							t.Fatalf("asked at step %d: rows %v were told, want %v; %v", n, j.told, want, j.names)
						}
					}
				})
			}
		}
	}
}

// Two waits that ask an ended watch under another view are both woken for the
// notice that takes the place of its fire.
func TestEveryWaitLearnsOfTheNoticeOfAnEndedWatch(t *testing.T) {
	j := newJourney(t, sqlshape.ModeSatisfied)
	j.unstorable = true
	j.register()
	j.write()
	j.engine.StepScheduler(t.Context())
	j.visibility = "-other"
	reconsider := func() {
		if _, _, err := j.arbiter.Reserve(t.Context(), "w_journey", j.route()); !errors.Is(err, ErrVisibilityChanged) {
			t.Fatalf("the fire of the old view: %v", err)
		}
		testutil.FailErr(t, "reconsider", j.engine.ReconsiderFires(t.Context(), j.route(), "w_journey"))
	}
	offers, cancel := j.arbiter.RegisterWaiter("w_journey")
	defer cancel()
	signalled(offers)
	j.during(1, func(string) { reconsider() })
	reconsider()
	if !signalled(offers) {
		t.Fatal("the second wait is not woken")
	}
	fire, ok, err := j.arbiter.Reserve(t.Context(), "w_journey", j.route())
	testutil.FailErr(t, "reserve the notice", err)
	if !ok || fire.Envelope.Reason != DeliveryBasisChanged || len(fire.Envelope.Rows) != 0 {
		t.Fatalf("got %t: %s with rows %+v", ok, fire.Envelope.Reason, fire.Envelope.Rows)
	}
}
