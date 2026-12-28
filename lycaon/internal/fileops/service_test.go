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

func TestRecoverySelectsSameStatesInMemoryAndSQLite(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	collect := func(t *testing.T, st *Store, personID string) []api.SourceOperationState {
		t.Helper()
		for i, state := range api.AllSourceOperationStateValues() {
			req := requestFixture()
			req.ID = fmt.Sprintf("op-%02d-%s", i, state)
			req.PersonID = personID
			req.State = state
			req.Phase = api.SourceOperationPhaseApplying
			req.CreatedAt, req.UpdatedAt = now, now
			if state.IsTerminal() {
				done := now
				req.CompletedAt = &done
			}
			_, created, err := st.InsertOrGet(t.Context(), req)
			testutil.FailErr(t, "insert "+string(state), err)
			if !created {
				t.Fatalf("expected new row for %s", state)
			}
		}
		var seen []api.SourceOperationState
		testutil.FailErr(t, "recover", st.Recover(t.Context(), func(_ context.Context, r Request) (Outcome, api.SourceOperationState, error) {
			seen = append(seen, r.State)
			return Outcome{}, r.State, nil
		}))
		slices.Sort(seen)
		return seen
	}

	memSeen := collect(t, NewStore(nil), "person")

	database := testdbfixture.Open(t, "recovery-parity.db")
	testdbseed.InsertProject(t, database, "project")
	var ownerID string
	testutil.FailErr(t, "read host owner", database.QueryRowContext(t.Context(), `SELECT id FROM people WHERE role='owner'`).Scan(&ownerID))
	sqlSeen := collect(t, NewStore(database), ownerID)

	want := api.SourceOperationStateRecoverableValues()
	slices.Sort(want)
	if !slices.Equal(memSeen, want) {
		t.Fatalf("memory recovery states = %v, want %v", memSeen, want)
	}
	if !slices.Equal(sqlSeen, want) {
		t.Fatalf("sqlite recovery states = %v, want %v", sqlSeen, want)
	}
	if !slices.Equal(memSeen, sqlSeen) {
		t.Fatalf("memory vs sqlite recovery mismatch: mem=%v sql=%v", memSeen, sqlSeen)
	}
}
