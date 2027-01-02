package fileops

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func requestFixture() Request {
	return Request{ID: "operation", ProjectID: "project", PersonID: "person", Operation: "renameProjectSource", Method: "POST", URI: "/source/rename", InputDigest: "digest", RootScope: "root"}
}

func TestFileOperationDurableReceiptAndRestart(t *testing.T) {
	database := testdbfixture.Open(t, "operations.db")
	testdbseed.InsertProject(t, database, "project")
	request := requestFixture()
	testutil.FailErr(t, "read host owner", database.QueryRowContext(t.Context(), `SELECT id FROM people WHERE role='owner'`).Scan(&request.PersonID))
	request.SessionID, request.Turn = "affiliated session", 17
	service := NewService(NewStore(database))
	run, _, err := service.Admit(t.Context(), request, false)
	testutil.FailErr(t, "persist admission", err)
	run.Report(t.Context(), "copying", 1234, 8<<30)
	restarted := NewService(NewStore(database))
	testutil.FailErr(t, "reconcile after restart", restarted.Recover(t.Context(), func(_ context.Context, held Request) (Outcome, api.SourceOperationState, error) {
		if held.EntriesProcessed != 1234 || held.BytesProcessed != 8<<30 || held.SessionID != request.SessionID || held.Turn != 17 {
			t.Fatalf("lost durable request fields: %+v", held)
		}
		return Outcome{Status: 204}, api.SourceOperationStateCompleted, nil
	}))
	completed, created, err := restarted.Admit(t.Context(), request, true)
	testutil.FailErr(t, "read completed request", err)
	if created || completed.Snapshot().State != "completed" || completed.Snapshot().ResponseStatus != 204 {
		t.Fatalf("replayed committed effect: %+v", completed.Snapshot())
	}
	listed, err := restarted.List(t.Context(), "project", request.PersonID)
	testutil.FailErr(t, "list owner requests", err)
	if len(listed) != 1 {
		t.Fatalf("request count=%d", len(listed))
	}
	other, err := restarted.List(t.Context(), "project", "another person")
	testutil.FailErr(t, "list other person's requests", err)
	if len(other) != 0 {
		t.Fatal("request crossed owner scope")
	}
}

func TestListOrdersSameSecondCompletionsBySubsecondTimestamp(t *testing.T) {
	database := testdbfixture.Open(t, "operations.db")
	testdbseed.InsertProject(t, database, "project")
	var personID string
	testutil.FailErr(t, "read host owner", database.QueryRowContext(t.Context(), `SELECT id FROM people WHERE role='owner'`).Scan(&personID))

	store := NewStore(database)
	// Seed >100 older rows so ordering must happen before the LIMIT 100 cutoff.
	olderBase := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	for i := range 102 {
		ts := olderBase.Add(time.Duration(i) * time.Second)
		r := requestFixture()
		r.ID, r.PersonID, r.State = fmt.Sprintf("op-old-%03d", i), personID, "completed"
		r.CreatedAt, r.UpdatedAt, r.CompletedAt = ts, ts, &ts
		testutil.FailErr(t, "insert older request", store.Insert(t.Context(), r))
	}

	t0 := time.Date(2026, 12, 29, 0, 0, 1, 0, time.UTC)
	t1 := time.Date(2026, 12, 29, 0, 0, 1, 500_000_000, time.UTC)
	t2 := time.Date(2026, 12, 29, 0, 0, 2, 0, time.UTC)

	first := requestFixture()
	first.ID, first.PersonID, first.State = "op-whole-second", personID, "completed"
	first.CreatedAt, first.UpdatedAt, first.CompletedAt = t0, t0, &t0
	second := requestFixture()
	second.ID, second.PersonID, second.State = "op-half-second", personID, "completed"
	second.CreatedAt, second.UpdatedAt, second.CompletedAt = t1, t1, &t1
	legacy := requestFixture()
	legacy.ID, legacy.PersonID, legacy.State = "op-legacy-offset", personID, "completed"
	legacy.CreatedAt, legacy.UpdatedAt, legacy.CompletedAt = t2, t2, &t2

	testutil.FailErr(t, "insert whole-second request", store.Insert(t.Context(), first))
	testutil.FailErr(t, "insert half-second request", store.Insert(t.Context(), second))
	testutil.FailErr(t, "insert legacy-offset request", store.Insert(t.Context(), legacy))
	t1a := t1.Add(100 * time.Microsecond)
	sameMillisecond := requestFixture()
	sameMillisecond.ID, sameMillisecond.PersonID, sameMillisecond.State = "op-same-millisecond", personID, "completed"
	sameMillisecond.CreatedAt, sameMillisecond.UpdatedAt, sameMillisecond.CompletedAt = t1a, t1a, &t1a
	testutil.FailErr(t, "insert same-millisecond request", store.Insert(t.Context(), sameMillisecond))
	// Rewrite whole-second and legacy-offset rows to legacy RFC3339 formats
	// (no fractional seconds, and +02:00 offset for 00:00:02Z) to prove instant ordering.
	_, err := database.ExecContext(t.Context(), `UPDATE source_file_requests SET completed_at = '2026-12-29T00:00:01Z' WHERE id = 'op-whole-second'`)
	testutil.FailErr(t, "rewrite legacy whole-second timestamp", err)
	_, err = database.ExecContext(t.Context(), `UPDATE source_file_requests SET completed_at = '2026-12-29T00:00:01.5Z' WHERE id = 'op-half-second'`)
	testutil.FailErr(t, "rewrite legacy half-second timestamp", err)
	_, err = database.ExecContext(t.Context(), `UPDATE source_file_requests SET completed_at = '2026-12-29T02:00:02+02:00' WHERE id = 'op-legacy-offset'`)
	testutil.FailErr(t, "rewrite legacy offset timestamp", err)

	listed, err := NewService(store).List(t.Context(), "project", personID)
	testutil.FailErr(t, "list requests", err)
	if len(listed) != 100 {
		t.Fatalf("listed count = %d, want 100", len(listed))
	}
	wantTop := []string{"op-legacy-offset", "op-same-millisecond", "op-half-second", "op-whole-second"}
	gotTop := []string{listed[0].ID, listed[1].ID, listed[2].ID, listed[3].ID}
	if !slices.Equal(gotTop, wantTop) {
		t.Fatalf("top order = %v, want %v", gotTop, wantTop)
	}
}

func TestStoredAndAPISourceStatesAgreeOnRecovery(t *testing.T) {
	apiStates := api.AllSourceOperationStateValues()
	dbStates := db.AllSourceFileRequestStateValues()
	if len(apiStates) != len(dbStates) {
		t.Fatalf("state count mismatch: api=%v db=%v", apiStates, dbStates)
	}
	for i, apiState := range apiStates {
		dbState := dbStates[i]
		if string(apiState) != string(dbState) {
			t.Fatalf("state[%d] mismatch: api=%q db=%q", i, apiState, dbState)
		}
		if apiState.IsRecoverable() != dbState.IsRecoverable() {
			t.Fatalf("state %q recoverable mismatch: api=%t db=%t", apiState, apiState.IsRecoverable(), dbState.IsRecoverable())
		}
		if apiState.IsTerminal() != dbState.IsTerminal() {
			t.Fatalf("state %q terminal mismatch: api=%t db=%t", apiState, apiState.IsTerminal(), dbState.IsTerminal())
		}
	}

	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			var store *Store
			personID := "person"
			if backend == "memory" {
				store = NewStore(nil)
			} else {
				database := testdbfixture.Open(t, "operations.db")
				testdbseed.InsertProject(t, database, "project")
				testutil.FailErr(t, "read host owner", database.QueryRowContext(t.Context(), `SELECT id FROM people WHERE role='owner'`).Scan(&personID))
				store = NewStore(database)
			}
			now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
			for _, st := range apiStates {
				r := requestFixture()
				r.ID = "op-" + string(st)
				r.PersonID = personID
				r.State = st
				r.CreatedAt, r.UpdatedAt = now, now
				if st.IsTerminal() {
					c := now
					r.CompletedAt = &c
				}
				testutil.FailErr(t, "insert "+string(st), store.Insert(t.Context(), r))
			}
			visited := make(map[api.SourceOperationState]bool)
			testutil.FailErr(t, "recover", store.Recover(t.Context(), func(_ context.Context, r Request) (Outcome, api.SourceOperationState, error) {
				visited[r.State] = true
				if r.State == api.SourceOperationStateFailed {
					return Outcome{Status: 200}, api.SourceOperationStateCompleted, nil
				}
				return Outcome{}, r.State, nil
			}))
			for _, st := range apiStates {
				if visited[st] != st.IsRecoverable() {
					t.Errorf("%s: state %q visited=%t, want %t", backend, st, visited[st], st.IsRecoverable())
				}
			}
			gotFailed, err := store.Get(t.Context(), "op-failed")
			testutil.FailErr(t, "get recovered failed", err)
			if gotFailed.State != api.SourceOperationStateCompleted {
				t.Fatalf("%s: failed request reconciled to completed became %q", backend, gotFailed.State)
			}
			gotCanceled, err := store.Get(t.Context(), "op-canceled")
			testutil.FailErr(t, "get canceled", err)
			if gotCanceled.State != api.SourceOperationStateCanceled {
				t.Fatalf("%s: canceled request changed to %q", backend, gotCanceled.State)
			}
		})
	}
}

func TestFileOperationObserversSeeEveryPersistedState(t *testing.T) {
	service := NewService(NewStore(nil))
	var states []string
	service.Observe(func(r Request) { states = append(states, string(r.State)+"/"+string(r.Phase)) })
	run, _, err := service.Admit(t.Context(), requestFixture(), false)
	testutil.FailErr(t, "admit", err)
	run.Execute(t.Context(), func(ctx context.Context) Outcome {
		testutil.FailErr(t, "commit boundary", run.BeginEffect(ctx))
		return Outcome{Status: 204}
	})
	want := []string{"queued/preparing", "running/preparing", "running/applying", "completed/applying"}
	if !slices.Equal(states, want) {
		t.Fatalf("observed states = %v, want %v", states, want)
	}
	if _, _, err := service.Admit(t.Context(), requestFixture(), false); err != nil {
		t.Fatalf("join completed: %v", err)
	}
	// Joining or replaying a retained result persists nothing new.
	if len(states) != len(want) {
		t.Fatalf("join notified observers: %v", states)
	}
}

func TestFileOperationJoinsAndRetainsCompletedResult(t *testing.T) {
	service := NewService(NewStore(nil))
	run, created, err := service.Admit(t.Context(), requestFixture(), false)
	testutil.FailErr(t, "admit", err)
	if !created {
		t.Fatal("first request was not created")
	}
	joined, created, err := service.Admit(t.Context(), requestFixture(), false)
	testutil.FailErr(t, "join", err)
	if joined != run || created {
		t.Fatal("duplicate admission created work")
	}
	var calls atomic.Int32
	run.Execute(t.Context(), func(context.Context) Outcome { calls.Add(1); return Outcome{Status: 200, Body: `{"path":"moved"}`} })
	replay, created, err := service.Admit(t.Context(), requestFixture(), true)
	testutil.FailErr(t, "completed retry", err)
	if created || calls.Load() != 1 || replay.Snapshot().ResponseBody != `{"path":"moved"}` {
		t.Fatal("completed result was not retained")
	}
	changed := requestFixture()
	changed.RootScope = "replacement root"
	if _, _, err := service.Admit(t.Context(), changed, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed root error=%v", err)
	}
}

func TestFileOperationCancellationCommitBoundary(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(map[bool]string{false: "preparing", true: "applying"}[commit], func(t *testing.T) {
			service := NewService(NewStore(nil))
			run, _, err := service.Admit(t.Context(), requestFixture(), false)
			testutil.FailErr(t, "admit", err)
			run.Execute(t.Context(), func(ctx context.Context) Outcome {
				if commit {
					testutil.FailErr(t, "commit boundary", run.BeginEffect(ctx))
				}
				err := service.Cancel("operation")
				if commit {
					if !errors.Is(err, ErrNotCancelable) {
						t.Fatalf("cancel after commit=%v", err)
					}
					return Outcome{Status: 204}
				}
				testutil.FailErr(t, "cancel preparation", err)
				if err := run.BeginEffect(ctx); !errors.Is(err, context.Canceled) {
					t.Fatalf("commit after cancel=%v", err)
				}
				<-ctx.Done()
				return Outcome{Status: 500}
			})
			want := api.SourceOperationStateCanceled
			if commit {
				want = api.SourceOperationStateCompleted
			}
			if got := run.Snapshot().State; got != want {
				t.Fatalf("state=%s want=%s", got, want)
			}
		})
	}
}

func TestFileOperationRecoveryReconcilesOnlyCommittedEffects(t *testing.T) {
	store := NewStore(nil)
	service := NewService(store)
	for _, id := range []string{"applied", "missing"} {
		request := requestFixture()
		request.ID = id
		_, _, err := service.Admit(t.Context(), request, false)
		testutil.FailErr(t, "admit", err)
	}
	restarted := NewService(store)
	testutil.FailErr(t, "recover", restarted.Recover(t.Context(), func(_ context.Context, r Request) (Outcome, api.SourceOperationState, error) {
		if r.ID == "applied" {
			return Outcome{Status: 204}, api.SourceOperationStateCompleted, nil
		}
		return Outcome{}, api.SourceOperationStateInterrupted, nil
	}))
	for id, want := range map[string]api.SourceOperationState{"applied": api.SourceOperationStateCompleted, "missing": api.SourceOperationStateInterrupted} {
		got, err := restarted.Get(t.Context(), id)
		testutil.FailErr(t, "read recovered result", err)
		if got.State != want {
			t.Fatalf("%s state=%s want=%s", id, got.State, want)
		}
	}
	request := requestFixture()
	request.ID = "missing"
	run, created, err := restarted.Admit(t.Context(), request, true)
	testutil.FailErr(t, "explicit retry", err)
	if !created {
		t.Fatal("retry did not create work")
	}
	run.Execute(t.Context(), func(context.Context) Outcome { return Outcome{Status: 204} })
}

func TestFileOperationRecoveryPagesUnsettledReceipts(t *testing.T) {
	database := testdbfixture.Open(t, "operations.db")
	testdbseed.InsertProject(t, database, "project")
	store := NewStore(database)
	request := requestFixture()
	testutil.FailErr(t, "read owner", database.QueryRowContext(t.Context(), `SELECT id FROM people WHERE role='owner'`).Scan(&request.PersonID))
	request.CreatedAt, request.UpdatedAt = time.Now().UTC(), time.Now().UTC()
	request.CompletedAt = new(request.UpdatedAt)
	for i := 0; i < 205; i++ {
		request.ID, request.State = fmt.Sprintf("operation-%03d", i), api.SourceOperationStateFailed
		if i%4 >= 2 {
			request.State = api.SourceOperationStateInterrupted
		}
		testutil.FailErr(t, "persist unsettled receipt", store.Insert(t.Context(), request))
	}
	seen := make(map[string]bool)
	testutil.FailErr(t, "page recovery", store.Recover(t.Context(), func(_ context.Context, r Request) (Outcome, api.SourceOperationState, error) {
		if seen[r.ID] {
			t.Fatalf("receipt revisited: %s", r.ID)
		}
		seen[r.ID] = true
		if len(seen)%2 == 0 {
			return Outcome{Status: 204}, api.SourceOperationStateCompleted, nil
		}
		return Outcome{}, api.SourceOperationStateInterrupted, nil
	}))
	if len(seen) != 205 {
		t.Fatalf("recovered %d receipts", len(seen))
	}
}

// Active work sorts by submission and finished work by completion, newest first
// in each group, so per-second progress saves do not reshuffle the list.
func TestFileOperationListOrdersBySubmissionThenCompletion(t *testing.T) {
	database := testdbfixture.Open(t, "operations.db")
	testdbseed.InsertProject(t, database, "project")
	store := NewStore(database)
	owner := ""
	testutil.FailErr(t, "read owner", database.QueryRowContext(t.Context(), `SELECT id FROM people WHERE role='owner'`).Scan(&owner))
	at := func(sec int) time.Time { return time.Date(2026, 9, 18, 12, 0, sec, 0, time.UTC) }
	insert := func(id string, state api.SourceOperationState, created, updated int, completed *time.Time) {
		t.Helper()
		request := requestFixture()
		request.ID, request.PersonID, request.State = id, owner, state
		request.CreatedAt, request.UpdatedAt, request.CompletedAt = at(created), at(updated), completed
		testutil.FailErr(t, "insert "+id, store.Insert(t.Context(), request))
	}
	insert("running-old-but-progressing", "running", 1, 59, nil)
	insert("queued-new", "queued", 5, 5, nil)
	insert("finished-late", "completed", 0, 40, new(at(40)))
	insert("finished-early", "failed", 2, 50, new(at(20)))
	requests, err := store.List(t.Context(), "project", owner)
	testutil.FailErr(t, "list", err)
	got := make([]string, 0, len(requests))
	for _, request := range requests {
		got = append(got, request.ID)
	}
	want := []string{"queued-new", "running-old-but-progressing", "finished-late", "finished-early"}
	if !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

// A request the host died under stopped at its last recorded progress, not at
// the next boot's recovery pass.
func TestFileOperationRecoveryDatesInterruptionAtLastProgress(t *testing.T) {
	database := testdbfixture.Open(t, "operations.db")
	testdbseed.InsertProject(t, database, "project")
	store := NewStore(database)
	request := requestFixture()
	testutil.FailErr(t, "read owner", database.QueryRowContext(t.Context(), `SELECT id FROM people WHERE role='owner'`).Scan(&request.PersonID))
	lastProgress := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
	request.State, request.CreatedAt, request.UpdatedAt = "running", lastProgress.Add(-time.Minute), lastProgress
	testutil.FailErr(t, "insert", store.Insert(t.Context(), request))
	testutil.FailErr(t, "recover", store.Recover(t.Context(), func(context.Context, Request) (Outcome, api.SourceOperationState, error) {
		return Outcome{}, api.SourceOperationStateInterrupted, nil
	}))
	got, err := store.Get(t.Context(), request.ID)
	testutil.FailErr(t, "get", err)
	if got.State != "interrupted" || got.CompletedAt == nil || !got.CompletedAt.Equal(lastProgress) {
		t.Fatalf("recovered = %s at %v, want interrupted at %s", got.State, got.CompletedAt, lastProgress)
	}
}

// A test host's hold keeps a run cancelable before its work starts, and a
// cancel ends the hold.
func TestFileOperationHoldKeepsTheRunCancelable(t *testing.T) {
	service := NewService(NewStore(nil))
	held := make(chan Request, 1)
	service.HoldBeforeWorkForTest(func(ctx context.Context, r Request) {
		held <- r
		<-ctx.Done()
	})
	run, _, err := service.Admit(t.Context(), requestFixture(), false)
	testutil.FailErr(t, "admit", err)
	worked := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		run.Execute(t.Context(), func(ctx context.Context) Outcome {
			worked = ctx.Err() == nil
			return Outcome{Status: 500}
		})
	}()
	if r := <-held; r.ID != "operation" || !r.Cancelable {
		t.Fatalf("held request = %+v, want the cancelable operation", r)
	}
	testutil.FailErr(t, "cancel the held run", service.Cancel("operation"))
	<-done
	if worked {
		t.Fatal("the canceled run's work ran with a live context")
	}
	if got := run.Snapshot().State; got != "canceled" {
		t.Fatalf("state=%s want=canceled", got)
	}
}

func TestServiceRecordsFirstAnswerAcrossCompletionAndStoreReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "operations.db")
	request := requestFixture()

	t.Run("record and complete", func(t *testing.T) {
		database := testdbfixture.OpenPath(t, dbPath)
		testdbseed.InsertProject(t, database, "project")
		testutil.FailErr(t, "read host owner", database.QueryRowContext(t.Context(), `SELECT id FROM people WHERE role='owner'`).Scan(&request.PersonID))

		service := NewService(NewStore(database))
		run, created, err := service.Admit(t.Context(), request, false)
		testutil.FailErr(t, "admit", err)
		if !created {
			t.Fatal("expected new run")
		}
		got, err := run.RecordFirstAnswer(t.Context(), FirstAnswerAccepted)
		testutil.FailErr(t, "record accepted first answer", err)
		if got != FirstAnswerAccepted {
			t.Fatalf("recorded first answer = %q, want %q", got, FirstAnswerAccepted)
		}
		// A second caller attempting to record a different kind sees the persisted latch.
		got, err = run.RecordFirstAnswer(t.Context(), FirstAnswerResult)
		testutil.FailErr(t, "re-record first answer", err)
		if got != FirstAnswerAccepted {
			t.Fatalf("subsequent RecordFirstAnswer = %q, want %q", got, FirstAnswerAccepted)
		}
		run.Execute(t.Context(), func(context.Context) Outcome {
			return Outcome{Status: 201, Body: `{"path":"a.txt"}`}
		})
		<-run.Done()

		// After completion removes the run from active, an exact replay still sees FirstAnswerAccepted.
		replay, created, err := service.Admit(t.Context(), request, false)
		testutil.FailErr(t, "replay admit", err)
		if created {
			t.Fatal("replay created a new run")
		}
		if got := replay.FirstAnswer(); got != FirstAnswerAccepted {
			t.Fatalf("post-completion replay FirstAnswer = %q, want %q", got, FirstAnswerAccepted)
		}
	})

	// Reopen the SQLite store from disk after the first subtest's cleanup closed it.
	t.Run("reopen and replay", func(t *testing.T) {
		reopened := testdbfixture.OpenPath(t, dbPath)
		restarted := NewService(NewStore(reopened))
		stored, err := restarted.Get(t.Context(), request.ID)
		testutil.FailErr(t, "get after reopen", err)
		if stored.FirstAnswerKind != FirstAnswerAccepted {
			t.Fatalf("reopened FirstAnswerKind = %q, want %q", stored.FirstAnswerKind, FirstAnswerAccepted)
		}
		reopenedReplay, created, err := restarted.Admit(t.Context(), request, false)
		testutil.FailErr(t, "reopened replay admit", err)
		if created {
			t.Fatal("reopened replay created a new run")
		}
		if got := reopenedReplay.FirstAnswer(); got != FirstAnswerAccepted {
			t.Fatalf("reopened replay FirstAnswer = %q, want %q", got, FirstAnswerAccepted)
		}
	})
}

// stateRow scans a stored request whose state column holds state.
type stateRow struct{ state string }

func (r stateRow) Scan(dest ...any) error {
	for _, d := range dest {
		switch v := d.(type) {
		case *string:
			*v = "2026-09-18T12:00:00Z"
		case *api.SourceOperationState:
			*v = api.SourceOperationState(r.state)
		}
	}
	return nil
}

func TestStoredRequestWithUndeclaredStateIsRefused(t *testing.T) {
	for _, state := range api.AllSourceOperationStateValues() {
		if _, err := scanRequest(stateRow{state: string(state)}); err != nil {
			t.Fatalf("declared state %q refused: %v", state, err)
		}
	}
	if _, err := scanRequest(stateRow{state: "undeclared"}); err == nil {
		t.Fatal("a stored request in an undeclared state must be refused")
	}
}
