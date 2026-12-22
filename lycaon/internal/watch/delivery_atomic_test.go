package watch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
)

func deliveryWatch(t *testing.T, s *Store, o Owner, mode DeliveryMode) RegisterReceipt {
	t.Helper()
	r, err := s.Register(t.Context(), RegisterRequest{Owner: o, Repeat: true, Delivery: mode, ExpiresAt: s.clock.Now().Add(time.Hour), Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone}}})
	testutil.FailErr(t, "register", err)
	return r
}

func deliveryMatch(t *testing.T, s *Store, r RegisterReceipt, occ string) RecordedMatch {
	t.Helper()
	m, ok, err := s.RecordMatch(t.Context(), r.WatchID, MatchInput{SourceKind: ConditionProcessDone, OccurrenceID: occ, Outcome: "satisfied", RetainedRef: "stored:" + occ, Evidence: map[string]any{"value": occ}}, nil)
	testutil.FailErr(t, "publish", err)
	if !ok {
		t.Fatal("missing observation")
	}
	return m
}

func TestDeliveryWinnerIsFrozen(t *testing.T) {
	for _, first := range []string{"cancel", "commit", "change", "stop"} {
		t.Run(first, func(t *testing.T) {
			ctx := t.Context()
			s, _, _, o := openTestWatchStore(t)
			a, b := deliveryWatch(t, s, o, DeliveryCollect), deliveryWatch(t, s, o, DeliveryCollect)
			ma, mb := deliveryMatch(t, s, a, "one"), deliveryMatch(t, s, b, "two")
			batch, ok, err := ReserveCollectBatch(ctx, s, o, inject.WatchDestination{Key: "both"})
			testutil.FailErr(t, "reserve", err)
			if !ok || len(batch.Matches) != 2 {
				t.Fatal(batch)
			}
			switch first {
			case "commit":
				testutil.FailErr(t, "commit", CommitCollectBatch(ctx, s, o.SessionID, batch.DeliveryID))
			case "change":
				_, err = s.SetDelivery(ctx, o, a.Handle, DeliveryWake)
				testutil.FailErr(t, "change", err)
			case "stop":
				_, err = s.FenceAndCancelSessions(ctx, []string{o.SessionID})
				testutil.FailErr(t, "stop", err)
			}
			if first == "change" || first == "stop" {
				testutil.FailErr(t, "late commit", CommitCollectBatch(ctx, s, o.SessionID, batch.DeliveryID))
			}
			receipt, err := s.Cancel(ctx, o, a.Handle)
			testutil.FailErr(t, "cancel", err)
			testutil.FailErr(t, "late commit", CommitCollectBatch(ctx, s, o.SessionID, batch.DeliveryID))
			testutil.FailErr(t, "late release", ReleaseCollectBatch(ctx, s, o.SessionID, batch.DeliveryID))
			if first == "commit" {
				if len(receipt.PriorDeliveryRefs) != 1 || receipt.PriorDeliveryRefs[0] != batch.DeliveryID || len(receipt.UnclaimedMatches) != 0 {
					t.Fatal(receipt)
				}
			} else if len(receipt.UnclaimedMatches) != 1 || receipt.UnclaimedMatches[0].MatchID != ma.MatchID || len(receipt.PriorDeliveryRefs) != 0 {
				t.Fatal(receipt)
			}
			if first == "stop" {
				testutil.FailErr(t, "clear fence", s.ClearSessionStopFence(ctx, o.SessionID))
			}
			next, ok, err := ReserveCollectBatch(ctx, s, o, inject.WatchDestination{Key: "after"})
			testutil.FailErr(t, "reclaim", err)
			if first == "stop" || first == "commit" {
				if ok {
					t.Fatal(next)
				}
				return
			}
			if !ok || len(next.Matches) != 1 || next.Matches[0].MatchID != mb.MatchID {
				t.Fatal(next)
			}
			testutil.FailErr(t, "commit unaffected", CommitCollectBatch(ctx, s, o.SessionID, next.DeliveryID))
			if _, ok, err := ReserveCollectBatch(ctx, s, o, inject.WatchDestination{Key: "last"}); ok || err != nil {
				t.Fatalf("duplicate=%v err=%v", ok, err)
			}
		})
	}
}

func TestTerminalCapacityFollowsEvidence(t *testing.T) {
	ctx := t.Context()
	s, clock, _, o := openTestWatchStore(t)
	var ids []string
	for i := range MaxTotalExplicitSlots {
		r := deliveryWatch(t, s, o, DeliveryCollect)
		deliveryMatch(t, s, r, fmt.Sprint(i))
		batch, _, err := ReserveCollectBatch(ctx, s, o, inject.WatchDestination{Key: fmt.Sprint(i)})
		testutil.FailErr(t, "reserve before terminal transition", err)
		ids = append(ids, batch.DeliveryID)
		if i%2 == 0 {
			clock.Advance(time.Hour)
			_, inserted, err := s.RecordMatch(ctx, r.WatchID, MatchInput{OccurrenceID: "late"}, nil)
			if err != nil || inserted {
				t.Fatalf("late observation inserted=%v err=%v", inserted, err)
			}
		} else {
			testutil.FailErr(t, "lose source", s.MarkSourceLost(ctx, r.WatchID))
		}
		v, err := s.Inspect(ctx, o, r.Handle)
		if err != nil || v.State != StateTerminal || v.PendingMatches != 1 {
			t.Fatalf("terminal=%+v err=%v", v, err)
		}
	}
	if _, err := s.Register(ctx, RegisterRequest{Owner: o, Repeat: true, Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone}}}); err == nil {
		t.Fatal("reserved terminal slots were reused")
	}
	for _, id := range ids {
		testutil.FailErr(t, "drain", CommitCollectBatch(ctx, s, o.SessionID, id))
	}
	var occupied int
	testutil.FailErr(t, "slots", s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM watch_registrations WHERE slot_released=0").Scan(&occupied))
	if occupied != 0 {
		t.Fatalf("still occupied %d", occupied)
	}
	deliveryWatch(t, s, o, DeliveryCollect)
}

func TestAuthorityIsRecheckedAtReplayAndClaim(t *testing.T) {
	ctx := t.Context()
	s, _, _, o := openTestWatchStore(t)
	a := deliveryWatch(t, s, o, DeliveryCollect)
	deliveryMatch(t, s, a, "private")
	batch, _, err := ReserveCollectBatch(ctx, s, o, inject.WatchDestination{Key: "frozen"})
	testutil.FailErr(t, "reserve", err)
	transient := errors.New("unavailable")
	setTestAuthority(s, func(context.Context, Registration) (bool, AuthorityReason, error) { return false, "", transient })
	if _, _, err := ReserveCollectBatch(ctx, s, o, inject.WatchDestination{Key: "frozen"}); !errors.Is(err, transient) {
		t.Fatalf("authority fault: %v", err)
	}
	revoke := func() {
		setTestAuthority(s, func(context.Context, Registration) (bool, AuthorityReason, error) {
			return false, AuthorityReasonOwnerAccessRevoked, nil
		})
	}
	revoke()
	replay, _, err := ReserveCollectBatch(ctx, s, o, inject.WatchDestination{Key: "frozen"})
	testutil.FailErr(t, "restricted replay", err)
	if replay.DeliveryID != batch.DeliveryID || len(replay.Matches) != 1 || !replay.Matches[0].Restricted || strings.Contains(FormatCollectedBatch(replay), "private") {
		t.Fatal(replay)
	}
	testutil.FailErr(t, "release", ReleaseCollectBatch(ctx, s, o.SessionID, batch.DeliveryID))
	s.SetMatchReceiptMint(func(context.Context, *sql.Tx, string, string, string) (string, error) {
		return "", errors.New("minted restricted evidence")
	})
	selected, err := s.SelectOrPark(ctx, SelectRequest{Owner: o, Handles: []string{a.Handle}})
	testutil.FailErr(t, "select restricted", err)
	if len(selected.Matches) != 1 || !selected.Matches[0].Restricted || strings.Contains(selected.Winner.Report, "private") {
		t.Fatal(selected)
	}
	setTestAuthority(s, ProjectRootAuthority(s.db))
	for i := range 5 {
		deliveryMatch(t, s, a, fmt.Sprintf("private-%d-%s", i, strings.Repeat("x", 1300)))
	}
	final, err := s.Cancel(ctx, o, a.Handle)
	testutil.FailErr(t, "cancel", err)
	if final.OmittedMatches == 0 || len(final.OmittedMatchRefs) != final.OmittedMatches || len(final.UnclaimedMatches)+final.OmittedMatches != 5 {
		t.Fatal(final)
	}
	revoke()
	masked, err := s.Cancel(ctx, o, a.Handle)
	testutil.FailErr(t, "replay final", err)
	if masked.ReceiptID != final.ReceiptID || len(masked.OmittedMatchRefs) > 0 || strings.Contains(fmt.Sprint(masked), "private") {
		t.Fatal(masked)
	}
}

func TestBlockedWakeDoesNotBlockDeadlines(t *testing.T) {
	h := newWW07StandingHarness(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := h.store
	o := Owner{Kind: OwnerSession, SessionID: "chat-1", ProjectID: h.projectID}
	createProgressWatch(t, h, "Probe", nil, awaitstore.Condition{Kind: "file_change", Root: "repo", Path: "watched.txt"})
	scheduled := createProgressWatch(t, h, "Timer", nil)
	started, drained := make(chan error, 1), make(chan struct{})
	s.SetAmbientWakeGate(AmbientWakeGate{DispatchTurn: func(ctx context.Context, _, _, _ string, a *sessionstore.SubmissionAdmission) error {
		err := admitTestWake(ctx, s, a)
		started <- err
		if err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}})
	r := deliveryWatch(t, s, o, DeliveryWake)
	deliveryMatch(t, s, r, "first")
	go func() { defer close(drained); s.RunAmbientWakes(ctx) }()
	testutil.FailErr(t, "admit blocking turn", <-started)
	deliveryMatch(t, s, r, "second")
	h.clock.Advance(15 * time.Minute)
	testutil.FailErr(t, "advance while blocked", s.AdvanceDue(ctx))
	if s.sampler.totalRuns != 1 || len(h.dispatched) != 1 || h.dispatched[0].WatchID != scheduled.WatchID {
		t.Fatalf("probes=%d timer=%v", s.sampler.totalRuns, h.dispatched)
	}
	if ok, err := s.TriggerAmbientWake(ctx, o.SessionID); ok || err != nil {
		t.Fatalf("concurrent dispatch=%v err=%v", ok, err)
	}
	cancel()
	<-drained
	if len(s.wakes.running) != 0 {
		t.Fatal("worker survived shutdown")
	}
}

func TestRecoveryResolvesRequestByAttemptAndSettledOutput(t *testing.T) {
	for _, settled := range []bool{true, false} {
		t.Run(fmt.Sprint(settled), func(t *testing.T) {
			ctx := t.Context()
			s, clock, db, o := openTestWatchStore(t)
			now := clock.Now().Format(time.RFC3339Nano)
			_, err := db.ExecContext(ctx, `INSERT INTO turns(id,session_id,project_id,origin,input_json,status,active_attempt_id,created_at,updated_at,progressed_at) VALUES('turn',?,?,'user','{}','running','attempt',?,?,?)`, o.SessionID, o.ProjectID, now, now, now)
			testutil.FailErr(t, "turn", err)
			_, err = db.ExecContext(ctx, `INSERT INTO turn_attempts(id,turn_id,attempt,status,phase,started_at,updated_at) VALUES('attempt','turn',1,'running','model',?,?)`, now, now)
			testutil.FailErr(t, "attempt", err)
			r := deliveryWatch(t, s, o, DeliveryCollect)
			m := deliveryMatch(t, s, r, "one")
			destination, err := inject.WatchDestinationFor(inject.WithWatchRequest(ctx, inject.WatchRequest{AttemptID: "attempt", Iteration: 1}))
			testutil.FailErr(t, "request destination", err)
			initial, _, err := ReserveCollectBatch(ctx, s, o, destination)
			testutil.FailErr(t, "reserve", err)
			deliveryMatch(t, s, r, "two")
			s = NewStore(db, clock, ProjectRootAuthority(db))
			testutil.FailErr(t, "recover outstanding", s.Recover(ctx))
			frozen, ok, err := ReserveCollectBatch(ctx, s, o, destination)
			if err != nil || !ok || frozen.DeliveryID != initial.DeliveryID || len(frozen.Matches) != 1 || frozen.Matches[0].MatchID != m.MatchID {
				t.Fatalf("replay=%+v err=%v", frozen, err)
			}
			if settled {
				_, err = db.ExecContext(ctx, `INSERT INTO model_outputs(id,turn_attempt_id,session_id,project_id,iteration,message_id,created_at,settled_at) VALUES('output','attempt',?,?,1,'message',?,?)`, o.SessionID, o.ProjectID, now, now)
				testutil.FailErr(t, "model output", err)
			}
			_, err = db.ExecContext(ctx, "UPDATE turn_attempts SET status='interrupted' WHERE id='attempt'")
			testutil.FailErr(t, "retire attempt", err)
			s = NewStore(db, clock, ProjectRootAuthority(db))
			testutil.FailErr(t, "recover retired", s.Recover(ctx))
			next, _, err := ReserveCollectBatch(ctx, s, o, inject.WatchDestination{Key: "different"})
			testutil.FailErr(t, "reserve remaining", err)
			want := 2
			if settled {
				want = 1
			}
			if len(next.Matches) != want || next.Matches[want-1].OccurrenceID != "two" {
				t.Fatal(next)
			}
		})
	}
}

// A reservation that names no provider attempt has nothing to wait for, so
// recovery releases it whatever its replay key looks like.
func TestRecoveryReleasesRequestReservationWithoutAttempt(t *testing.T) {
	for _, key := range []string{"render:00000000-0000-4000-8000-000000000001", `{"attempt_id":"attempt","iteration":1}`, "opaque"} {
		t.Run(key, func(t *testing.T) {
			ctx := t.Context()
			s, clock, db, o := openTestWatchStore(t)
			r := deliveryWatch(t, s, o, DeliveryCollect)
			m := deliveryMatch(t, s, r, "one")
			if _, ok, err := ReserveCollectBatch(ctx, s, o, inject.WatchDestination{Key: key}); err != nil || !ok {
				t.Fatalf("reserve ok=%v err=%v", ok, err)
			}
			s = NewStore(db, clock, ProjectRootAuthority(db))
			testutil.FailErr(t, "recover", s.Recover(ctx))
			next, ok, err := ReserveCollectBatch(ctx, s, o, inject.WatchDestination{Key: "after-recovery"})
			if err != nil || !ok || len(next.Matches) != 1 || next.Matches[0].MatchID != m.MatchID {
				t.Fatalf("released match not redelivered: batch=%+v ok=%v err=%v", next, ok, err)
			}
		})
	}
}

func TestWakeOverflowEligibilityAndAuthority(t *testing.T) {
	ctx := t.Context()
	s, clock, _, o := openTestWatchStore(t)
	ready, workflow := false, false
	var turns []string
	s.SetAmbientWakeGate(AmbientWakeGate{
		SessionEligible: func(context.Context, string) (bool, bool) { return ready, true },
		WorkflowAdmit:   func(context.Context, string) (bool, bool) { return workflow, true },
		DispatchTurn: func(ctx context.Context, _, _, text string, a *sessionstore.SubmissionAdmission) error {
			if err := admitTestWake(ctx, s, a); err != nil {
				return err
			}
			turns = append(turns, text)
			return nil
		},
	})
	for i := range cap(s.wakes.queue) {
		s.OfferAmbientWake(fmt.Sprintf("background-%d", i))
	}
	collect := deliveryWatch(t, s, o, DeliveryCollect)
	for i := range 4 {
		deliveryMatch(t, s, collect, fmt.Sprintf("large-%d-%s", i, strings.Repeat("x", 1480)))
	}
	denied, valid := deliveryWatch(t, s, o, DeliveryWake), deliveryWatch(t, s, o, DeliveryWake)
	deliveryMatch(t, s, denied, "private")
	deliveryMatch(t, s, valid, "wake-trigger")
	setTestAuthority(s, func(_ context.Context, r Registration) (bool, AuthorityReason, error) {
		return r.WatchID != denied.WatchID, AuthorityReasonOwnerAccessRevoked, nil
	})
	for len(s.wakes.queue) > 0 {
		driveWake(t, s)
	}
	advance := func() {
		clock.Advance(5 * time.Second)
		testutil.FailErr(t, "retry", s.AdvanceDue(ctx))
		driveWake(t, s)
	}
	advance()
	ready = true
	advance()
	if len(turns) != 0 {
		t.Fatal(turns)
	}
	workflow = true
	advance()
	if len(turns) != 1 || strings.Contains(turns[0], "private") || !strings.Contains(turns[0], "wake-trigger") {
		t.Fatal(turns)
	}
	advance()
	if len(turns) != 1 {
		t.Fatal(turns)
	}
}

func TestObservationRespectsRetirementDuringAuthorityCheck(t *testing.T) {
	store, _, _, owner := openTestWatchStore(t)
	watch := deliveryWatch(t, store, owner, DeliveryCollect)
	retired := false
	setTestAuthority(store, func(ctx context.Context, reg Registration) (bool, AuthorityReason, error) {
		setTestAuthority(store, ProjectRootAuthority(store.db))
		_, err := store.Cancel(ctx, reg.Owner, reg.Handle)
		testutil.FailErr(t, "retire watch during authorization", err)
		retired = true
		return true, "", nil
	})
	_, published, err := store.RecordMatch(t.Context(), watch.WatchID, MatchInput{
		SourceKind: ConditionProcessDone, OccurrenceID: "done", Outcome: "satisfied",
	}, nil)
	testutil.FailErr(t, "attempt observation", err)
	if !retired || published {
		t.Fatalf("retired=%v, published=%v", retired, published)
	}
}

func TestCompactionAcknowledgementTracksCommittedSnapshot(t *testing.T) {
	ctx := t.Context()
	s, _, _, o := openTestWatchStore(t)
	rec := deliveryWatch(t, s, o, DeliveryCollect)
	fill := func(prefix string) {
		for i := range MaxBufferedMatches + 1 {
			deliveryMatch(t, s, rec, fmt.Sprintf("%s-%d", prefix, i))
		}
	}
	reserve := func(key string) CollectedBatch {
		t.Helper()
		batch, ok, err := ReserveCollectBatch(ctx, s, o, inject.WatchDestination{Key: key})
		testutil.FailErr(t, "reserve", err)
		if !ok || batch.Overflow == nil {
			t.Fatal("lost compaction summary")
		}
		return batch
	}
	fill("original")
	first := reserve("aborted")
	testutil.FailErr(t, "release", ReleaseCollectBatch(ctx, s, o.SessionID, first.DeliveryID))
	second := reserve("retry")
	fill("concurrent")
	testutil.FailErr(t, "commit old snapshot", CommitCollectBatch(ctx, s, o.SessionID, second.DeliveryID))
	last := reserve("updated")
	if first.Overflow.LastSeq != second.Overflow.LastSeq || last.Overflow.LastSeq <= second.Overflow.LastSeq {
		t.Fatal("release or commit lost compaction progress")
	}
	testutil.FailErr(t, "commit new snapshot", CommitCollectBatch(ctx, s, o.SessionID, last.DeliveryID))
	view, err := s.Inspect(ctx, o, rec.Handle)
	testutil.FailErr(t, "read back", err)
	if view.Overflow != nil {
		t.Fatal("committed summary still pending")
	}
}
