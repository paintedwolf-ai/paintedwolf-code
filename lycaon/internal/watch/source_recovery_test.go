package watch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func (sm *Sampler) subscriberCountLocked() int {
	total := 0
	for _, g := range sm.groupsByID {
		total += len(g.subscribers)
	}
	return total
}

func TestSamplerCapacityIsAtomicAcrossOwnersAndRecovery(t *testing.T) {
	store, clock, database, owner := openTestWatchStore(t)
	ctx := t.Context()
	register := func(who Owner, n int) (RegisterReceipt, error) {
		var conditions []awaitstore.Condition
		var ports []uint16
		for i := range n {
			port := uint16(4020 + i)
			ports = append(ports, port)
			conditions = append(conditions, awaitstore.Condition{Kind: "port_ready", Host: "127.0.0.1", Port: port})
		}
		return store.Register(ctx, RegisterRequest{Owner: who, Authority: Authority{LoopbackGranted: true, LoopbackPorts: ports}, Repeat: true, Conditions: conditions})
	}
	assertCount := func(want int) {
		t.Helper()
		store.sampler.mu.Lock()
		defer store.sampler.mu.Unlock()
		if got := store.sampler.subscriberCountLocked(); got != want {
			t.Fatalf("subscribers: got %d want %d", got, want)
		}
		var reserved int
		testutil.FailErr(t, "count durable reservations", database.QueryRowContext(ctx, `SELECT COALESCE(SUM(json_array_length(conditions_json)),0) FROM watch_registrations WHERE state='live'`).Scan(&reserved))
		if reserved != want {
			t.Fatalf("durable reservations: got %d want %d", reserved, want)
		}
	}
	for left := MaxSamplerSubscribers - 2; left > 0; left -= api.AgentWatchConditionsMaxItems {
		who := owner
		who.SessionID = fmt.Sprintf("capacity-%d", left)
		testdbseed.InsertSession(t, database, who.SessionID, owner.ProjectID)
		_, err := register(who, min(left, api.AgentWatchConditionsMaxItems))
		testutil.FailErr(t, "fill sample slots", err)
	}
	first, err := register(owner, 1)
	testutil.FailErr(t, "reserve penultimate slot", err)
	_, err = register(owner, 2)
	var refusal *CapacityError
	if !errors.As(err, &refusal) || refusal.SamplerLimit != MaxSamplerSubscribers {
		t.Fatalf("expected probe capacity rejection, got %v", err)
	}
	assertCount(MaxSamplerSubscribers - 1)
	_, err = store.Cancel(ctx, owner, first.Handle)
	testutil.FailErr(t, "release slot", err)
	_, err = register(owner, 2)
	testutil.FailErr(t, "reserve two slots", err)
	assertCount(MaxSamplerSubscribers)
	store = NewStore(database, clock, ProjectRootAuthority(database))
	testutil.FailErr(t, "recover full sampler", store.Recover(ctx))
	reg, dir := newWW04ToolRegistry(t, store)
	testutil.FailErr(t, "seed selector", os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("baseline"), 0o644))
	invocation := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: owner.ProjectID, SessionID: owner.SessionID, ToolCallID: "at-capacity", Agent: "coordinator"},
		Source:   tools.InvocationSource{ActiveRootID: "repo", Roots: []projectroot.RootRef{{ID: "repo", Label: "repo", Path: dir, IsPrimary: true}}},
	}
	_, rejection := callWW04Tool(t, reg, "watch", map[string]any{
		"conditions": []any{map[string]any{"kind": "file_change", "root": "repo", "path": "tracked.txt"}},
	}, invocation)
	if rejection == nil || rejection.Code != policycode.WatchCapacityReached || rejection.Data["reason"] != refusal.Error() {
		t.Fatalf("saturated file selector did not surface the sampled capacity error: %+v", rejection)
	}
	assertCount(MaxSamplerSubscribers)
}

func TestSourceAlternativesRepeatAcrossReversalRestartAndConcurrentNotifications(t *testing.T) {
	store, clock, database, owner := openTestWatchStore(t)
	ctx := t.Context()
	dir := t.TempDir()
	initTestGitRepo(t, dir)
	root := testdbseed.InsertProjectRootWithID(t, database, owner.ProjectID, "repeat-root", dir)
	write := func(value string) {
		t.Helper()
		testutil.FailErr(t, "write ref", os.WriteFile(filepath.Join(dir, ".git", "refs", "heads", "main"), []byte(strings.Repeat(value, 40)+"\n"), 0o644))
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "value"), []byte(value), 0o644))
	}
	write("1")
	receipt, err := store.Register(ctx, RegisterRequest{Owner: owner, Repeat: true,
		Authority:  Authority{ProjectDir: dir, Roots: []WatchRootGrant{{Label: "repo", RootID: root, Path: dir}}},
		Conditions: []awaitstore.Condition{{Kind: "git_ref", Root: "repo", Ref: "refs/heads/main"}, {Kind: "file_change", Root: "repo", Path: "value"}},
	})
	testutil.FailErr(t, "register repeating sources", err)
	for index, value := range []string{"2", "1", "2"} {
		write(value)
		if index == 2 {
			store = NewStore(database, clock, ProjectRootAuthority(database))
			testutil.FailErr(t, "recover changed sources", store.Recover(ctx))
		}
		done := make(chan error, 2)
		for range cap(done) {
			go func() { done <- store.NotifyWorkspaceChange(ctx, owner.ProjectID, dir) }()
		}
		for range cap(done) {
			testutil.FailErr(t, "reconcile duplicate notices", <-done)
		}
		view, err := store.Inspect(ctx, owner, receipt.Handle)
		testutil.FailErr(t, "inspect repeating sources", err)
		if view.PendingMatches != 2*(index+1) {
			t.Fatalf("transition %d: %d matches", index+1, view.PendingMatches)
		}
	}
}

func TestRegistrationGapAndRecoveryUseSameProducerFacts(t *testing.T) {
	store, clock, database, owner := openTestWatchStore(t)
	ctx := t.Context()
	configure := func(store *Store, baseline bool) {
		process, output, coordinator := baseline, baseline, baseline
		store.SetProcessLookup(func(_ context.Context, _, handle string) (ProcessCompletionFact, bool, error) {
			if process {
				process = false
				return ProcessCompletionFact{}, false, nil
			}
			return ProcessCompletionFact{OccurrenceID: "process_done:" + handle, Handle: handle, Outcome: "satisfied"}, true, nil
		})
		store.SetProcessOutputLookup(func(context.Context, string, string) (bgprocess.ProcessOutputState, error) {
			if output {
				output = false
				return bgprocess.ProcessOutputState{Running: true, NextCursor: 3}, nil
			}
			return bgprocess.ProcessOutputState{Running: true, NextCursor: 7, ProcessEndCursor: 7}, nil
		})
		store.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
			snap := WorkerWatchStateSnapshot{SettledWorkers: []SettledWorkerFact{{JobID: "old", Status: "complete"}}}
			if coordinator {
				coordinator = false
				return snap, nil
			}
			snap.SettledWorkers = append(snap.SettledWorkers, SettledWorkerFact{JobID: "new", Status: "complete"})
			snap.CompletedScans = []ScanDoneFact{{ScanID: "done", Status: "complete"}}
			return snap, nil
		})
	}
	configure(store, true)
	receipt, err := store.Register(ctx, RegisterRequest{Owner: owner, Repeat: true, Conditions: []awaitstore.Condition{
		{Kind: ConditionProcessDone, Handles: []string{"finished"}}, {Kind: "process_output", Handle: "stream"}, {Kind: "next_worker_done"}, {Kind: "scan_done"},
	}})
	testutil.FailErr(t, "register during producer changes", err)
	if receipt.PendingMatches != 4 {
		t.Fatalf("subscription did not close producer gaps: %+v", receipt)
	}
	store = NewStore(database, clock, ProjectRootAuthority(database))
	configure(store, false)
	testutil.FailErr(t, "recover observed sources", store.Recover(ctx))
	batch, has, err := ReserveCollectBatch(ctx, store, owner, inject.WatchDestination{Key: "observe"})
	testutil.FailErr(t, "collect recovered sources", err)
	if !has || len(batch.Matches) != 4 {
		t.Fatalf("history leaked or fact replayed: %+v", batch)
	}
}

// The last output of a command and its exit reach a watch through two readers.
// The reader of the exit looked at the watch before the other one's output was
// recorded, and it is the only one that is told about the exit.
func TestAnExitEndsTheWatchWhoeverRecordsTheLastOutput(t *testing.T) {
	ctx := t.Context()
	store, _, _, owner := openTestWatchStore(t)
	state := bgprocess.ProcessOutputState{Running: true}
	store.SetProcessOutputLookup(func(context.Context, string, string) (bgprocess.ProcessOutputState, error) { return state, nil })
	receipt, err := store.Register(ctx, RegisterRequest{Owner: owner, Repeat: true, Conditions: []awaitstore.Condition{{Kind: "process_output", Handle: "build"}}})
	testutil.FailErr(t, "watch a command", err)

	written := bgprocess.ProcessOutputState{Running: true, NextCursor: 7, ProcessEndCursor: 7}
	exited := bgprocess.ProcessOutputState{HasExit: true, NextCursor: 7, ProcessEndCursor: 7}
	reads := 0
	store.SetProcessOutputLookup(func(context.Context, string, string) (bgprocess.ProcessOutputState, error) {
		reads++
		if reads == 1 {
			return exited, store.NotifyProcessOutput(ctx, owner.SessionID, "build")
		}
		return written, nil
	})
	testutil.FailErr(t, "report the exit", store.NotifyProcessOutput(ctx, owner.SessionID, "build"))
	view, err := store.Inspect(ctx, owner, receipt.Handle)
	testutil.FailErr(t, "inspect the watch", err)
	if view.State != StateTerminal || view.PendingMatches != 1 {
		t.Fatalf("watch of an exited command is %s with %d matches", view.State, view.PendingMatches)
	}
}

func TestCommittedSubscriptionSurvivesUnavailableProducerSnapshot(t *testing.T) {
	ctx := t.Context()
	store, clock, _, owner := openTestWatchStore(t)
	reads := 0
	store.SetProcessLookup(func(_ context.Context, _, handle string) (ProcessCompletionFact, bool, error) {
		reads++
		switch reads {
		case 1:
			return ProcessCompletionFact{}, false, nil
		case 2:
			return ProcessCompletionFact{}, false, errors.New("producer unavailable")
		default:
			return ProcessCompletionFact{OccurrenceID: "settled", Handle: handle, Outcome: "satisfied"}, true, nil
		}
	})
	receipt, err := store.Register(ctx, RegisterRequest{Owner: owner, Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"done"}}}})
	testutil.FailErr(t, "retain committed receipt", err)
	clock.Advance(time.Second)
	testutil.FailErr(t, "retry missing producer snapshot", store.AdvanceDue(ctx))
	view, err := store.Inspect(ctx, owner, receipt.Handle)
	testutil.FailErr(t, "inspect completion", err)
	if view.State != StateTerminal || view.PendingMatches != 1 || view.LatestMatch == nil || view.LatestMatch.OccurrenceID != "settled" {
		t.Fatalf("completion missed after replay retry: %+v", view)
	}
}
