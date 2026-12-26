package watch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watchkind"
	"github.com/lycaon/lycaon/pkg/api"
)

type watchedHappening struct {
	condition awaitstore.Condition
	happens   func(*Store, context.Context, string) error
}

func workerHappens(ev WorkerWatchEvent) func(*Store, context.Context, string) error {
	return func(s *Store, ctx context.Context, sessionID string) error {
		_, err := s.RecordWorkerEvent(ctx, sessionID, ev)
		return err
	}
}

// eachWatch tells every live watch of the session by itself, as the clock and the probes do.
func eachWatch(tell func(context.Context, *Store, Registration) error) func(*Store, context.Context, string) error {
	return func(s *Store, ctx context.Context, sessionID string) error {
		regs, err := liveSessionWatches(s, ctx, sessionID)
		failed := []error{err}
		for _, reg := range regs {
			failed = append(failed, tell(ctx, s, reg))
		}
		return errors.Join(failed...)
	}
}

func probeAnswers(cond awaitstore.Condition) watchedHappening {
	return watchedHappening{cond, eachWatch(func(ctx context.Context, s *Store, reg Registration) error {
		_, err := applySubscriberProbeOutcome(s, ctx, probeSubscriber{watchID: reg.WatchID}, cond, probeOutcome{Known: true, Satisfied: true, Status: 200})
		return err
	})}
}

// watchedHappenings says how each declared kind that rests on no folder comes
// about. The worker that ends is job-ends; the one that asks is builder.
func watchedHappenings(t *testing.T) map[string]watchedHappening {
	t.Helper()
	out := map[string]watchedHappening{
		"process_done": {awaitstore.Condition{}, func(s *Store, ctx context.Context, sessionID string) error {
			_, err := s.RecordProcessCompletion(ctx, sessionID, ProcessCompletionFact{OccurrenceID: "run-1", Handle: "command-1", Outcome: awaitstore.OutcomeSatisfied})
			return err
		}},
		"process_output": {awaitstore.Condition{Handle: "command-1"}, func(s *Store, ctx context.Context, sessionID string) error {
			s.SetProcessOutputLookup(func(context.Context, string, string, int64) (bgprocess.ProcessOutputState, error) {
				return bgprocess.ProcessOutputState{Running: true, HasProcessBytes: true, NextCursor: 10, ProcessEndCursor: 10}, nil
			})
			return s.NotifyProcessOutput(ctx, sessionID, "command-1")
		}},
		"next_worker_done":        {awaitstore.Condition{}, workerHappens(WorkerWatchEvent{Kind: "terminal", JobID: "job-ends", Outcome: "satisfied", Status: "complete"})},
		"worker_failed":           {awaitstore.Condition{}, workerHappens(WorkerWatchEvent{Kind: "terminal", JobID: "job-ends", Outcome: string(awaitstore.OutcomeFailed), Status: "failed"})},
		"all_workers_idle":        {awaitstore.Condition{}, workerHappens(WorkerWatchEvent{Kind: "state", AllWorkersIdle: true})},
		"overlay_promote_pending": {awaitstore.Condition{}, workerHappens(WorkerWatchEvent{Kind: "state", OverlayPromotePending: true})},
		"worker_decision_needed": {awaitstore.Condition{}, func(s *Store, ctx context.Context, sessionID string) error {
			return s.RecordWorkerDecisions(ctx, sessionID+":builder")
		}},
		"scan_done": {awaitstore.Condition{}, func(s *Store, ctx context.Context, sessionID string) error {
			_, err := s.RecordScanDone(ctx, sessionID, ScanDoneFact{ScanID: "scan-1", Status: "complete"})
			return err
		}},
		"http_ready": probeAnswers(awaitstore.Condition{Kind: "http_ready", URL: "http://127.0.0.1:18080/health", StatusMin: 200, StatusMax: 299}),
		"port_ready": probeAnswers(awaitstore.Condition{Kind: "port_ready", Port: 18080}),
		"timer": {awaitstore.Condition{DelayMS: 60000}, eachWatch(func(ctx context.Context, s *Store, reg Registration) error {
			return fireWatchTimer(ctx, s, reg.WatchID, s.clock.Now().Add(time.Minute))
		})},
	}
	declared := watchkind.Matching(func(k watchkind.Kind) bool { return !k.SourceBacked })
	if cases := slices.Sorted(maps.Keys(out)); !slices.Equal(cases, declared) {
		t.Fatalf("cases for %v, declared are %v", cases, declared)
	}
	for kind, c := range out {
		c.condition.Kind = kind
		out[kind] = c
	}
	return out
}

// However one watch is damaged, every other watch hears of what happens, and
// nothing is held for the damaged one.
func TestADamagedWatchKeepsNothingFromTheOthers(t *testing.T) {
	for _, damage := range []string{"conditions_json", "authority_json", "cursors_json", "expires_at"} {
		for name, c := range watchedHappenings(t) {
			t.Run(name+"/"+damage, func(t *testing.T) {
				store, _, _, owner := openTestWatchStore(t)
				var handles []string
				for i := range 2 {
					registered, err := store.Register(t.Context(), RegisterRequest{
						Owner: owner, InvocationID: fmt.Sprintf("watch-%d", i), Conditions: []awaitstore.Condition{c.condition},
					})
					testutil.FailErr(t, "register a watch", err)
					handles = append(handles, registered.Handle)
				}
				storeDecision(t, store, owner.SessionID, "builder", "job-asks", api.WorkerDecisionRequest{Question: "Which one?"})
				_, err := store.db.ExecContext(t.Context(), `UPDATE watch_registrations SET `+damage+` = '"damaged"' WHERE handle = ?`, handles[0])
				testutil.FailErr(t, "damage the first watch", err)

				var told atomic.Int32
				store.RecordOrHold(t.Context(), Happening{Key: name, Session: owner.SessionID, Record: func(ctx context.Context) error {
					told.Add(1)
					return c.happens(store, ctx, owner.SessionID)
				}})
				store.AskAgain(t.Context())
				view, err := store.Inspect(t.Context(), owner, handles[1])
				testutil.FailErr(t, "inspect the other watch", err)
				if view.LatestMatch == nil || told.Load() != 1 {
					t.Fatalf("told %d times, match %+v", told.Load(), view.LatestMatch)
				}
			})
		}
	}
}

// A damaged watch is logged once however often it is met, and again only when it
// was read in between.
func TestAWatchIsLoggedOncePerDamage(t *testing.T) {
	store, _, _, owner := openTestWatchStore(t)
	registered, err := store.Register(t.Context(), RegisterRequest{Owner: owner, Conditions: []awaitstore.Condition{watchedHappenings(t)["next_worker_done"].condition}})
	testutil.FailErr(t, "register a watch", err)
	regs, err := queryRegistrations(t.Context(), store, store.db, `SELECT `+registrationColumns+` FROM watch_registrations`)
	if err != nil || len(regs) != 1 || regs[0].Handle != registered.Handle {
		t.Fatalf("read the watch: %+v, %v", regs, err)
	}
	reg := regs[0]

	var entries bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&entries, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(before) })
	for damages := range 2 {
		for _, c := range []struct {
			expiresAt        string
			readable, logged int
		}{{"damaged", 0, 1}, {"damaged", 0, 1}, {"damaged otherwise", 0, 2}, {reg.Lifecycle.ExpiresAt.Format(time.RFC3339Nano), 1, 2}} {
			_, err := store.db.ExecContext(t.Context(), `UPDATE watch_registrations SET expires_at = ? WHERE watch_id = ?`, c.expiresAt, reg.WatchID)
			testutil.FailErr(t, "write the watch", err)
			regs, err := queryRegistrations(t.Context(), store, store.db, `SELECT `+registrationColumns+` FROM watch_registrations`)
			testutil.FailErr(t, "read the watches", err)
			if logged := strings.Count(entries.String(), "watch_id="+reg.WatchID); len(regs) != c.readable || logged != 2*damages+c.logged {
				t.Fatalf("damage %d: %d watches read and %d entries", damages, len(regs), logged)
			}
		}
	}
}

// While the folder of one condition cannot be checked, the watch's other
// conditions work for every reader, nothing is lost, and the watch says which
// one sees nothing.
func TestAnUncheckedFolderKeepsNothingFromTheOtherConditions(t *testing.T) {
	for kind, c := range watchedHappenings(t) {
		for _, reader := range []string{"wake", "request", "wait"} {
			// A repeating timer wakes nobody.
			timed := watchkind.Is(kind, watchkind.IsScheduled)
			if timed && reader == "wake" {
				continue
			}
			t.Run(kind+"/"+reader, func(t *testing.T) {
				f := newUncheckedFolder(t, c.condition, map[bool]DeliveryMode{true: DeliveryCollect, false: DeliveryWake}[timed])
				f.answers = false
				storeDecision(t, f.store, f.owner.SessionID, "builder", "job-asks", api.WorkerDecisionRequest{Question: "Which one?"})
				told := 0
				f.store.RecordOrHold(t.Context(), Happening{Key: kind, Session: f.owner.SessionID, Record: func(ctx context.Context) error {
					told++
					return c.happens(f.store, ctx, f.owner.SessionID)
				}})
				f.store.AskAgain(t.Context())
				view, err := f.store.Inspect(t.Context(), f.owner, f.watch.Handle)
				testutil.FailErr(t, "inspect the watch", err)
				if told != 1 || view.LatestMatch == nil || view.LatestMatch.SourceKind != kind || view.LatestMatch.Restricted || !slices.Equal(view.UncheckedConditions, []string{"file_change"}) {
					t.Fatalf("told %d times; the watch says %+v", told, view)
				}
				if got := f.read(reader, "first"); len(got) != 1 || got[0].SourceKind != kind || got[0].Restricted {
					t.Fatalf("while the folder cannot be checked: %+v", got)
				}
				// A wait that has only what is held back goes on until it can be told.
				if reader == "wait" {
					if got := f.read(reader, "second"); len(got) != 0 {
						t.Fatalf("the wait ended with %+v", got)
					}
					f.store.AskAgain(t.Context())
					if len(f.woken) != 0 {
						t.Fatalf("the wait was woken with %+v", f.woken)
					}
				}
				f.answers = true
				f.store.AskAgain(t.Context())
				got := f.woken
				if reader != "wait" {
					got = f.read(reader, "second")
				}
				if !slices.ContainsFunc(got, func(m RecordedMatch) bool { return m.SourceKind == "file_change" && !m.Restricted }) {
					t.Fatalf("the change was not kept: %+v", got)
				}
			})
		}
	}
}

// What a request has taken is told again without what cannot be checked. So is
// what a canceled watch leaves, which includes what no turn has confirmed.
func TestWhatWasTakenIsToldAgainWithoutAnUncheckedFolder(t *testing.T) {
	f := newUncheckedFolder(t, awaitstore.Condition{Kind: "scan_done"}, DeliveryCollect)
	if got := f.read("request", "first"); len(got) != 1 || got[0].Restricted {
		t.Fatalf("the request took %+v", got)
	}
	_, err := f.store.RecordScanDone(t.Context(), f.owner.SessionID, ScanDoneFact{ScanID: "scan-1", Status: "complete"})
	testutil.FailErr(t, "record the scan", err)
	f.change("change-2")
	f.answers = false
	if again := f.read("request", "first"); len(again) != 1 || again[0].Outcome != string(awaitstore.OutcomeUnavailable) || !again[0].Restricted {
		t.Fatalf("the change was told again as %+v", again)
	}
	receipt, err := f.store.Cancel(t.Context(), f.owner, f.watch.Handle)
	testutil.FailErr(t, "cancel the watch", err)
	if len(receipt.UnclaimedMatches) != 3 {
		t.Fatalf("the final receipt holds %+v", receipt.UnclaimedMatches)
	}
	for _, m := range receipt.UnclaimedMatches {
		if m.Restricted != (m.SourceKind == "file_change") {
			t.Fatalf("the final receipt holds %+v", m)
		}
	}
}

// uncheckedFolder is a watch on one condition and on a file that has changed,
// in a folder that can be checked only while answers is set.
type uncheckedFolder struct {
	*testing.T
	store   *Store
	owner   Owner
	watch   RegisterReceipt
	answers bool
	woken   []RecordedMatch
}

func newUncheckedFolder(t *testing.T, condition awaitstore.Condition, delivery DeliveryMode) *uncheckedFolder {
	t.Helper()
	store, _, database, owner := openTestWatchStore(t)
	testdbseed.InsertProjectRoot(t, database, owner.ProjectID, t.TempDir())
	auth, err := ProjectAuthority(t.Context(), database, owner.ProjectID)
	testutil.FailErr(t, "read the project's folders", err)
	f := &uncheckedFolder{T: t, store: store, owner: owner, answers: true}
	f.watch, err = store.Register(t.Context(), RegisterRequest{
		Owner: owner, Authority: auth, Repeat: true, Delivery: delivery,
		Conditions: []awaitstore.Condition{condition, {Kind: "file_change", Root: auth.Roots[0].RootID, Path: "watched.txt"}},
	})
	testutil.FailErr(t, "register the watch", err)
	setTestAuthority(store, func(_ context.Context, reg Registration) (bool, AuthorityReason, error) {
		if f.answers || !reg.NeedsRootGrant() {
			return true, "", nil
		}
		return false, AuthorityReasonSourceUnavailable, fmt.Errorf("%w: git refuses", ErrSourceUnchecked)
	})
	store.SetLeaseWakeHandler(func(_ context.Context, _ awaitstore.Lease, winner awaitstore.Condition) {
		var report watchWinnerReport
		testutil.FailErr(t, "decode what woke the wait", json.Unmarshal([]byte(winner.Report), &report))
		f.woken = append(f.woken, report.Matches...)
	})
	f.change("change-1")
	return f
}

func (f *uncheckedFolder) change(occurrence string) {
	f.Helper()
	_, recorded, err := f.store.RecordMatch(f.Context(), f.watch.WatchID, MatchInput{
		SourceKind: "file_change", OccurrenceID: occurrence, Outcome: awaitstore.OutcomeSatisfied, Evidence: map[string]any{"path": "watched.txt"},
	}, nil)
	if err != nil || !recorded {
		f.Fatalf("record the change: %t, %v", recorded, err)
	}
}

// read is what a reader is told now. A wake is given back; a wait with nothing to tell parks.
func (f *uncheckedFolder) read(reader, key string) []RecordedMatch {
	f.Helper()
	switch reader {
	case "wake":
		batch, _, _, err := prepareAmbientWakeBatch(f.Context(), f.store, f.owner.SessionID, f.store.clock.Now())
		testutil.FailErr(f.T, "prepare a wake", err)
		testutil.FailErr(f.T, "give the wake back", releaseAmbientWakeBatch(f.Context(), f.store, f.owner.SessionID, batch.DeliveryID))
		return batch.Matches
	case "request":
		batch, _, err := ReserveCollectBatch(f.Context(), f.store, f.owner, inject.WatchDestination{Key: key})
		testutil.FailErr(f.T, "collect", err)
		return batch.Matches
	}
	selected, err := f.store.SelectOrPark(f.Context(), SelectRequest{
		Owner: f.owner, Handles: []string{f.watch.Handle}, AllowPark: true,
		ParkLease: awaitstore.Lease{SessionID: f.owner.SessionID, ProjectID: f.owner.ProjectID, ToolCallID: key},
	})
	testutil.FailErr(f.T, "wait", err)
	if selected.Parked != (len(selected.Matches) == 0) {
		f.Fatalf("the wait answered %+v", selected)
	}
	return selected.Matches
}

// A producer that cannot answer keeps nothing from the watch's other conditions
// when the facts are read again.
func TestAnUnansweredProducerKeepsNothingFromTheOthers(t *testing.T) {
	unanswered := errors.New("the producer does not answer")
	for _, producer := range []awaitstore.Condition{{Kind: "process_done", Handles: []string{"command-1"}}, {Kind: "process_output", Handle: "command-1"}} {
		t.Run(producer.Kind, func(t *testing.T) {
			store, _, _, owner := openTestWatchStore(t)
			registered, err := store.Register(t.Context(), RegisterRequest{
				Owner: owner, Repeat: true, Conditions: []awaitstore.Condition{producer, {Kind: "scan_done"}, {Kind: "all_workers_idle"}},
			})
			testutil.FailErr(t, "register the watch", err)
			store.SetProcessLookup(func(context.Context, string, string) (ProcessCompletionFact, bool, error) {
				return ProcessCompletionFact{}, false, unanswered
			})
			store.SetProcessOutputLookup(func(context.Context, string, string, int64) (bgprocess.ProcessOutputState, error) {
				return bgprocess.ProcessOutputState{}, unanswered
			})
			store.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
				return WorkerWatchStateSnapshot{CompletedScans: []ScanDoneFact{{ScanID: "scan-1", Status: "complete"}}}, nil
			})
			err = retryProducerFacts(t.Context(), store, registered.WatchID)
			view, inspectErr := store.Inspect(t.Context(), owner, registered.Handle)
			testutil.FailErr(t, "inspect the watch", inspectErr)
			if !errors.Is(err, unanswered) || view.LatestMatch == nil || view.LatestMatch.SourceKind != "scan_done" {
				t.Fatalf("the facts were read with %v; the watch says %+v", err, view)
			}
		})
	}
}

// A question that does not decode keeps no other worker's question back, and
// its worker still waits for an answer.
func TestADamagedQuestionKeepsNothingFromTheOthers(t *testing.T) {
	store, _, _, owner := openTestWatchStore(t)
	registered, err := store.Register(t.Context(), RegisterRequest{Owner: owner, Repeat: true, Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed"}}})
	testutil.FailErr(t, "register the watch", err)
	ask := func(worker string) string {
		return storeDecision(t, store, owner.SessionID, worker, "job-"+worker, api.WorkerDecisionRequest{Question: "Which one?"})
	}
	damaged := ask("builder")
	testutil.FailErr(t, "tell the first question", store.RecordWorkerDecisions(t.Context(), damaged))
	_, err = store.db.ExecContext(t.Context(), `UPDATE worker_decisions SET decision_json = '"damaged"' WHERE child_session_id = ?`, damaged)
	testutil.FailErr(t, "damage the first question", err)
	told := 0
	store.RecordOrHold(t.Context(), Happening{Key: "asks", Record: func(ctx context.Context) error {
		told++
		return store.RecordWorkerDecisions(ctx, damaged)
	}})
	other := ask("fixer")
	store.RecordOrHold(t.Context(), Happening{Key: "asks", Record: func(ctx context.Context) error {
		told++
		return store.RecordWorkerDecisions(ctx, other)
	}})
	store.AskAgain(t.Context())
	view, err := store.Inspect(t.Context(), owner, registered.Handle)
	testutil.FailErr(t, "inspect the watch", err)
	want := map[string]string{"builder": decisionStatusOpen, "fixer": decisionStatusOpen}
	if told != 2 || view.PendingMatches != 2 || !maps.Equal(view.DecisionStatus, want) {
		t.Fatalf("told %d times; the watch says %+v", told, view)
	}
}

// What happens while a pass reads is kept: the pass drops only what it told, and
// the session's next event waits its turn.
func TestAPassKeepsWhatHappensWhileItReads(t *testing.T) {
	store, _, _, _ := openTestWatchStore(t)
	unanswered := errors.New("the store does not answer")
	var refuses atomic.Bool
	refuses.Store(true)
	reads, release := make(chan struct{}), make(chan struct{})
	told := make(chan string, 8)
	happens := func(key, state string) Happening {
		return Happening{Key: key, Session: "session-1", Record: func(context.Context) error {
			if refuses.Load() {
				return unanswered
			}
			if state == "first" {
				close(reads)
				<-release
			}
			told <- key + " " + state
			return nil
		}}
	}
	store.RecordOrHold(t.Context(), happens("command", "first"))
	refuses.Store(false)
	passed := make(chan struct{})
	go func() {
		defer close(passed)
		store.AskAgain(t.Context())
	}()
	testutil.AwaitClosed(t, "the pass reads", reads)
	store.AskAgain(t.Context())
	store.RecordOrHold(t.Context(), happens("command", "second"))
	store.RecordOrHold(t.Context(), happens("worker", "ends"))
	if len(told) != 0 {
		t.Fatalf("%q was told before what came first", <-told)
	}
	close(release)
	testutil.AwaitClosed(t, "the pass ends", passed)
	store.AskAgain(t.Context())
	store.AskAgain(t.Context())
	close(told)
	var order []string
	for one := range told {
		order = append(order, one)
	}
	if fmt.Sprint(order) != "[command first command second worker ends]" {
		t.Fatalf("told %q", order)
	}
}
