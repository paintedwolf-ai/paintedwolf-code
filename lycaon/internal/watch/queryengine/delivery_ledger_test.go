package queryengine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

// fireFixture is a session with one repeating subscription over a database
// that outlives its engines.
type fireFixture struct {
	sessions *store.Repositories
	route    RouteContext
	revision int64
	rows     []Row
	refused  *sqlshape.AuthorizerFacts

	engine  *Engine
	arbiter *SQLDeliveryArbiter
	// down makes the arbiter refuse, as a host that stops before it offers.
	down bool
	// offered holds the reasons of the fires offered since the last start.
	offered []DeliveryReason
}

func (f *fireFixture) Present(ctx context.Context, id string, env DeliveryEnvelope) error {
	if f.down {
		return errors.New("host stopped")
	}
	f.offered = append(f.offered, env.Reason)
	return f.arbiter.Present(ctx, id, env)
}

func (f *fireFixture) OnRelease(released func(string)) { f.arbiter.OnRelease(released) }

func (f *fireFixture) Hold(ctx context.Context, env DeliveryEnvelope) (func(), bool) {
	return f.arbiter.Hold(ctx, env)
}

func (f *fireFixture) ForgetWithdrawn(ctx context.Context, watchID string) {
	f.arbiter.ForgetWithdrawn(ctx, watchID)
}

func (f *fireFixture) LookAgain(handle string) { f.arbiter.LookAgain(handle) }

func newFireFixture(t *testing.T) *fireFixture {
	t.Helper()
	sessions := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	f := &fireFixture{sessions: sessions, revision: 1, route: RouteContext{
		ProjectID: testdbseed.DefaultProjectID, SessionID: sess.ID, OwnerID: sess.ID, Role: "coordinator", VisibilityFingerprint: "wide",
	}}
	f.start(t)
	_, refusal, err := f.engine.Register(t.Context(), RegisterInput{
		WatchID: "watch", Handle: "w_watch", Route: f.route, Repeat: true,
		Request: sqlshape.AnalyzeRequest{Database: "$db/records.db", SQL: "SELECT id, status FROM scan_findings", Mode: sqlshape.ModeSatisfied},
	})
	if err != nil || refusal != nil {
		t.Fatalf("register: refusal %v, error %v", refusal, err)
	}
	return f
}

// start replaces the engine and the arbiter, as a restarted host does.
func (f *fireFixture) start(t *testing.T) {
	t.Helper()
	f.offered = nil
	database := f.sessions.DB()
	retained := NewSQLRetainedBodyStore(database, watch.RealClock{}, unscreened)
	position := func() PositionVector {
		return PositionVector{Entries: map[StoreKey]int64{{Database: "$db/records.db", Store: "main", Table: "scan_findings"}: f.revision}}
	}
	f.arbiter = NewSQLDeliveryArbiter(database, retained, nil)
	f.engine = NewEngine(Config{
		Catalog: contractCatalog(), KeyProvider: contractKey(), Arbiter: f,
		Store: NewSQLStore(database, retained),
		Evaluator: &mockEvaluator{
			validateOK: true,
			authFn: func(RouteContext, sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
				if f.refused != nil {
					return *f.refused
				}
				return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
			},
			wmFn: func(context.Context, RouteContext, *sqlshape.Analysis) (PositionVector, OccurrenceWatermark, error) {
				return position(), OccurrenceWatermark{}, nil
			},
			evalFn: func(_ RouteContext, sub *Subscription) (EvalSnapshot, error) {
				if f.refused != nil {
					_, err := AnalyzeStored(sub.Request, contractCatalog(), *f.refused)
					return EvalSnapshot{}, err
				}
				return EvalSnapshot{Columns: []string{"id", "status"}, Rows: slices.Clone(f.rows), Complete: true, Position: position()}, nil
			},
		},
	})
	_, err := f.engine.RestoreFromStore(t.Context())
	testutil.FailErr(t, "restore subscriptions", err)
}

// fire makes the subscription fire for one row.
func (f *fireFixture) fire(t *testing.T, id string, persistable bool) {
	t.Helper()
	for _, rows := range [][]Row{nil, {{Values: []sqlshape.ParamValue{sqlshape.TextParam(id), sqlshape.TextParam("open")}, Persistable: persistable}}} {
		f.rows = rows
		f.revision++
		f.engine.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Database: "$db/records.db", Store: "main", Table: "scan_findings"}})
		f.engine.StepScheduler(t.Context())
	}
}

// reserve returns the next fire and the ID of its row, or "" without one.
func (f *fireFixture) reserve(t *testing.T, visibility string) (Fire, string) {
	t.Helper()
	route := f.route
	route.VisibilityFingerprint = visibility
	fire, ok, err := f.arbiter.Reserve(t.Context(), "w_watch", route)
	testutil.FailErr(t, "reserve", err)
	if !ok {
		return Fire{}, ""
	}
	if len(fire.Envelope.Rows) != 1 {
		t.Fatalf("fire has %d rows", len(fire.Envelope.Rows))
	}
	return fire, fire.Envelope.Rows[0].Values[0].Text
}

func (f *fireFixture) storeResult(t *testing.T, fires ...string) {
	t.Helper()
	var ends []api.ShownEnd
	for _, fire := range fires {
		ends = append(ends, owedresults.KindWatchFire.End(fire))
	}
	testutil.FailErr(t, "store result", f.sessions.Transcript.AppendMessages(t.Context(), f.route.SessionID,
		api.Message{ID: "question", Role: api.MessageRoleUser, Content: "go"},
		api.Message{ID: "result", Role: api.MessageRoleTool, Content: "{}", ShownEnds: ends}))
}

// A host can stop after any step. The fire waits for the next wait until a
// stored message shows it, and a rewind of that message makes it wait again.
func TestAFireWaitsUntilAStoredMessageShowsIt(t *testing.T) {
	for _, stop := range []string{"recorded", "offered", "reserved", "stored", "rewound"} {
		t.Run(stop, func(t *testing.T) {
			f := newFireFixture(t)
			f.down = stop == "recorded"
			f.fire(t, "f1", true)
			if stop != "recorded" && stop != "offered" {
				fire, id := f.reserve(t, "wide")
				if id != "f1" {
					t.Fatalf("reserved %q", id)
				}
				if stop != "reserved" {
					f.storeResult(t, fire.ID)
				}
			}
			if stop == "rewound" {
				rewind := store.RewindOperation{ID: "rewind", SessionID: f.route.SessionID, AnchorMessageID: "question", InputDigest: "test"}
				testutil.FailErr(t, "prepare rewind", f.sessions.Rewind.PrepareRewind(t.Context(), rewind))
				testutil.FailErr(t, "apply rewind files", f.sessions.Rewind.SetRewindPhase(t.Context(), rewind.ID, "files_applied", ""))
				_, err := f.sessions.Rewind.CommitRewind(t.Context(), rewind.ID, rewind.SessionID, rewind.AnchorMessageID, api.RewindSessionResponse{})
				testutil.FailErr(t, "commit rewind", err)
			}
			f.down = false
			f.start(t)
			want := "f1"
			if stop == "stored" {
				want = ""
			}
			if _, got := f.reserve(t, "wide"); got != want {
				t.Fatalf("after a stop at %q the next wait gets %q, want %q", stop, got, want)
			}
		})
	}
}

// Two waits never hold the same fire, and one released is the next to go.
func TestAReservedFireBelongsToOneWait(t *testing.T) {
	f := newFireFixture(t)
	f.fire(t, "f1", true)
	f.fire(t, "f2", true)
	first, id := f.reserve(t, "wide")
	_, other := f.reserve(t, "wide")
	if id != "f1" || other != "f2" {
		t.Fatalf("two waits hold %q and %q", id, other)
	}
	offers, stop := f.arbiter.RegisterWaiter("w_watch")
	defer stop()
	first.Release()
	select {
	case <-offers:
	default:
		t.Fatal("a released fire woke no wait")
	}
	if _, id := f.reserve(t, "wide"); id != "f1" {
		t.Fatalf("the next wait gets %q", id)
	}
}

// A fire that cannot be given yet keeps its place before the later ones.
func TestAFireThatCannotBeGivenYetHoldsUpTheLaterOnes(t *testing.T) {
	for _, tc := range []struct {
		name, hinder, clear string
		want                error
	}{
		{"captured under another visibility", `visibility_fingerprint = 'other'`, `visibility_fingerprint = 'wide'`, ErrVisibilityChanged},
		{"not offered", `offered_at = NULL`, `offered_at = created_at`, nil},
		{"looked at", "", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFireFixture(t)
			f.fire(t, "f1", true)
			f.fire(t, "f2", true)
			var first DeliveryEnvelope
			testutil.FailErr(t, "read first fire", f.sessions.DB().QueryRowContext(t.Context(),
				`SELECT presentation_id, handle, session_id FROM watch_query_deliveries ORDER BY id LIMIT 1`).Scan(&first.PresentationID, &first.Handle, &first.RecipientSessionID))
			change := func(set string) {
				t.Helper()
				_, err := f.sessions.DB().ExecContext(t.Context(), `UPDATE watch_query_deliveries SET `+set+` WHERE presentation_id = ?`, first.PresentationID)
				testutil.FailErr(t, "change first fire", err)
			}
			free := func() { change(tc.clear) }
			if tc.hinder == "" {
				release, ok := f.arbiter.Hold(t.Context(), first)
				if !ok {
					t.Fatal("the first fire is held already")
				}
				free = release
			} else {
				change(tc.hinder)
			}
			if fire, ok, err := f.arbiter.Reserve(t.Context(), "w_watch", f.route); ok || !errors.Is(err, tc.want) {
				t.Fatalf("reserved %+v, %v", fire.Envelope, err)
			}
			free()
			for _, want := range []string{"f1", "f2"} {
				if _, id := f.reserve(t, "wide"); id != want {
					t.Fatalf("reserved %q, want %q", id, want)
				}
			}
		})
	}
}

// A narrower reader is refused without using the fire up.
func TestAFireOutlivesARefusedReader(t *testing.T) {
	f := newFireFixture(t)
	f.fire(t, "f1", true)
	narrow := f.route
	narrow.VisibilityFingerprint = "narrow"
	if _, ok, err := f.arbiter.Reserve(t.Context(), "w_watch", narrow); ok || !errors.Is(err, ErrVisibilityChanged) {
		t.Fatalf("a narrower reader gets %v, %v", ok, err)
	}
	if _, id := f.reserve(t, "wide"); id != "f1" {
		t.Fatalf("after the refusal the reader it was made for gets %q", id)
	}
}

// Rows that may not be stored reach a wait of the same host and no table.
func TestAFireStoresNoWithheldRow(t *testing.T) {
	f := newFireFixture(t)
	f.fire(t, "only-in-memory", false)
	var stored string
	testutil.FailErr(t, "read fire", f.sessions.DB().QueryRowContext(t.Context(),
		`SELECT envelope_json || (SELECT coalesce(group_concat(body_json), '') FROM watch_query_retained_bodies) FROM watch_query_deliveries`).Scan(&stored))
	if strings.Contains(stored, "only-in-memory") {
		t.Fatalf("stored %s", stored)
	}
	if _, id := f.reserve(t, "wide"); id != "only-in-memory" {
		t.Fatalf("the wait gets %q", id)
	}
}

// A fire keeps every row it is about, however large, also after a restart.
func TestAFireKeepsAllOfItsRows(t *testing.T) {
	f := newFireFixture(t)
	f.rows = nil
	for i := range 200 {
		f.rows = append(f.rows, Row{Values: []sqlshape.ParamValue{sqlshape.IntParam(int64(i)), sqlshape.TextParam(strings.Repeat("x", 500))}, Persistable: true})
	}
	f.revision++
	f.engine.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Database: "$db/records.db", Store: "main", Table: "scan_findings"}})
	f.engine.StepScheduler(t.Context())
	f.start(t)
	fire, ok, err := f.arbiter.Reserve(t.Context(), "w_watch", f.route)
	if err != nil || !ok {
		t.Fatalf("reserve = %t, %v", ok, err)
	}
	if len(fire.Envelope.Rows) != len(f.rows) || fire.Envelope.DeliveredCount != len(f.rows) {
		t.Fatalf("the fire shows %d rows and counts %d, want %d", len(fire.Envelope.Rows), fire.Envelope.DeliveredCount, len(f.rows))
	}
}

// A subscription that has ended still owes its fires, and after a restart its
// handle still finds them. Its owner's stop takes back what was not offered yet,
// and lost authority everything that no message showed.
func TestAnEndedSubscriptionStillOwesItsFires(t *testing.T) {
	lost := []TerminalReason{TerminalAuthorityLost, TerminalRelationRemoved}
	for _, reason := range []TerminalReason{
		TerminalCompleted, TerminalExpired, TerminalCanceled, TerminalAuthorityLost,
		TerminalRelationRemoved, TerminalBudget, TerminalSQLError, TerminalSessionStopped,
	} {
		for _, offered := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/offered=%t", reason, offered), func(t *testing.T) {
				f := newFireFixture(t)
				f.down = !offered
				f.fire(t, "f1", true)
				testutil.FailErr(t, "end subscription", f.engine.store.CancelAtomic(t.Context(), "watch", reason))
				f.down = false
				f.start(t)
				want := "f1"
				if slices.Contains(lost, reason) || !offered && reason == TerminalCanceled {
					want = ""
				}
				if _, got := f.reserve(t, "wide"); got != want {
					t.Fatalf("the next wait gets %q, want %q", got, want)
				}
				if want == "" {
					return
				}
				if _, err := f.engine.AuthorizeHandle(t.Context(), f.route, "w_watch"); err != nil {
					t.Fatalf("the handle of an owed fire: %v", err)
				}
			})
		}
	}
}

func TestAStoredQuestionEndsTheSameWayWhereverItsReaderFindsTheChange(t *testing.T) {
	for _, tc := range []struct {
		facts sqlshape.AuthorizerFacts
		want  TerminalReason
	}{
		{sqlshape.AuthorizerFacts{Refused: &sqlshape.Refusal{Reason: sqlshape.RefusalUnknownObject}}, TerminalSQLError},
		{sqlshape.AuthorizerFacts{Compiled: true, Removed: []string{"scan_findings"}}, TerminalRelationRemoved},
		{sqlshape.AuthorizerFacts{Compiled: true, Withheld: []string{"scan_findings"}}, TerminalAuthorityLost},
	} {
		for _, first := range []string{"delivery", "restart", "evaluation", "wait"} {
			t.Run(string(tc.want)+"/"+first, func(t *testing.T) {
				ctx := t.Context()
				f := newFireFixture(t)
				f.down = first == "delivery"
				f.fire(t, "previous", true)
				f.down = false
				f.refused = &tc.facts
				switch first {
				case "delivery":
					f.engine.deliveries.retry(ctx, "watch")
					if tc.want == TerminalSQLError && !slices.Equal(f.offered, []DeliveryReason{DeliverySatisfied, DeliveryTerminal}) {
						t.Fatalf("offered %v, want the end after the fire", f.offered)
					}
				case "restart":
					f.start(t)
				case "evaluation":
					f.revision++
					f.engine.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Database: "$db/records.db", Store: "main", Table: "scan_findings"}})
					f.engine.StepScheduler(ctx)
				case "wait":
					if _, err := f.engine.AuthorizeHandle(ctx, f.route, "w_watch"); errors.Is(err, ErrAuthorityRevoked) {
						_, err := f.engine.EndUnreadable(ctx, f.route, "w_watch")
						testutil.FailErr(t, "end unreadable", err)
					} else {
						testutil.FailErr(t, "read prior answer", err)
					}
				}
				f.start(t)
				if tc.want == TerminalSQLError {
					fire, id := f.reserve(t, "wide")
					if id != "previous" {
						t.Fatalf("prior answer = %q", id)
					}
					defer fire.Release()
				}
				notice, ok, err := f.arbiter.Reserve(ctx, "w_watch", f.route)
				testutil.FailErr(t, "read notice", err)
				if !ok || notice.Envelope.TerminalReason != tc.want || len(notice.Envelope.Rows) != 0 {
					t.Fatalf("notice = %+v, want %s without rows", notice.Envelope, tc.want)
				}
				notice.Release()
			})
		}
	}
}

// A fire that a job printed is told with the job's end. A job whose end the
// session is never told leaves it to the next wait.
func TestAFireInTheOutputOfAJobIsToldWithTheJobsEnd(t *testing.T) {
	for name, told := range map[string]bool{"the end is told": true, "nobody is told of the end": false} {
		t.Run(name, func(t *testing.T) {
			f := newFireFixture(t)
			f.fire(t, "f1", true)
			fire, _ := f.reserve(t, "wide")
			database := f.sessions.DB()
			_, err := database.ExecContext(t.Context(), `INSERT INTO process_runs (handle, attempt, session_id, incarnation, mode, backgrounded, command, started_at)
				VALUES ('job', 1, ?, 'boot', 'background', 1, 'wait', '2026-01-01T00:00:00Z')`, f.route.SessionID)
			testutil.FailErr(t, "start a job", err)
			testutil.FailErr(t, "leave the fire with the job", f.arbiter.LeaveWithJob(t.Context(), fire.ID, "job"))
			fire.Release()
			unread := func(when string, want bool) {
				t.Helper()
				held, id := f.reserve(t, "wide")
				if id != "" {
					held.Release()
				}
				waiting, err := f.arbiter.Waiting(t.Context(), f.route.SessionID, "w_watch")
				testutil.FailErr(t, "count the waiting fires", err)
				if (id != "") != want || (waiting == 1) != want {
					t.Fatalf("%s: a wait gets %q and %d are waiting, want one: %t", when, id, waiting, want)
				}
			}
			unread("while the job runs", false)
			testutil.FailErr(t, "end the job", db.InTx(t.Context(), database, db.New(database), nil, func(_ *db.Queries, tx *sql.Tx) error {
				if _, err := tx.ExecContext(t.Context(), `UPDATE process_runs SET ended_at = '2026-01-01T00:01:00Z', outcome = 'succeeded', sub_state = 'exited', exit_code = 0, refusals = 0`); err != nil || !told {
					return err
				}
				return owedresults.OpenProcessTx(t.Context(), tx, f.route.SessionID, "job", 1, time.Now())
			}))
			unread("once the job ended", !told)
			if !told {
				return
			}
			testutil.FailErr(t, "tell the end", db.InTx(t.Context(), database, db.New(database), nil, func(_ *db.Queries, tx *sql.Tx) error {
				_, err := owedresults.CloseTx(t.Context(), tx, f.route.SessionID, owedresults.ClosedByOpening, "message",
					[]owedresults.Occurrence{{Kind: owedresults.KindProcess, SourceID: "job", Attempt: 1}})
				return err
			}))
			unread("once the end was told", false)
			owed, err := owedresults.Open(t.Context(), database, f.route.SessionID)
			testutil.FailErr(t, "read what is owed", err)
			if len(owed) != 0 {
				t.Fatalf("still owed: %+v", owed)
			}
		})
	}
}
