package loopwake

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func declaredWaitTriggers(t *testing.T) []WaitTrigger {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "subscription.go", nil, 0)
	if err != nil {
		t.Fatalf("parse subscription.go: %v", err)
	}
	var out []WaitTrigger
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			ident, ok := vs.Type.(*ast.Ident)
			if !ok || ident.Name != "WaitTrigger" {
				continue
			}
			for i, val := range vs.Values {
				lit, ok := val.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Fatalf("non-string WaitTrigger %s", vs.Names[i].Name)
				}
				raw := lit.Value[1 : len(lit.Value)-1]
				out = append(out, WaitTrigger(raw))
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("expected non-empty WaitTrigger enum from subscription.go")
	}
	return out
}

// TestRestoredWaitsRetainEveryTriggerKindAcrossRestoreAndRecovery enumerates
// every declared WaitTrigger in subscription.go and verifies that both
// restoreWaitRequest (runtime and persisted lease paths) and RecoverWaitLeases
// preserve the trigger subscription and its handle bindings.
func TestRestoredWaitsRetainEveryTriggerKindAcrossRestoreAndRecovery(t *testing.T) {
	conditionsByTrigger := map[WaitTrigger]awaitstore.Condition{
		WaitTriggerNextWorkerDone: {Kind: string(WaitTriggerNextWorkerDone), Handles: []string{"worker-1"}},
		WaitTriggerAllWorkersIdle: {Kind: string(WaitTriggerAllWorkersIdle)},
		WaitTriggerOverlayPromote: {Kind: string(WaitTriggerOverlayPromote)},
		WaitTriggerScanDone:       {Kind: string(WaitTriggerScanDone)},
		WaitTriggerProcessDone:    {Kind: string(WaitTriggerProcessDone), Handles: []string{"proc-1"}},
		WaitTriggerOutputIdle:     {Kind: string(WaitTriggerOutputIdle), Handle: "proc-1", IdleMS: 5000},
		WaitTriggerWatchMatch:     {Kind: string(WaitTriggerWatchMatch), Handles: []string{"watch-1"}},
		WaitTriggerHTTPReady:      {Kind: string(WaitTriggerHTTPReady), URL: "https://example.test/health"},
		WaitTriggerPortReady:      {Kind: string(WaitTriggerPortReady), Host: "127.0.0.1", Port: 8080},
	}
	nonConditionTriggers := map[WaitTrigger]bool{
		WaitTriggerTimer:       true, // implicit coordinator deadline trigger
		WaitTriggerProgramDone: true, // host-only parked program trigger
	}
	durableOnlyTriggers := map[WaitTrigger]bool{
		WaitTriggerOutputIdle: true,
		WaitTriggerWatchMatch: true,
		WaitTriggerHTTPReady:  true,
		WaitTriggerPortReady:  true,
	}

	declared := declaredWaitTriggers(t)
	for _, trig := range declared {
		if nonConditionTriggers[trig] {
			continue
		}
		cond, ok := conditionsByTrigger[trig]
		if !ok {
			t.Fatalf("WaitTrigger %q declared in subscription.go is not covered by restored-wait invariants", trig)
		}

		t.Run(string(trig), func(t *testing.T) {
			database := testdbfixture.Open(t, "wait-inv.db")
			sessionID := "sess-" + string(trig)
			testdbseed.InsertSession(t, database, sessionID, testdbseed.DefaultProjectID)
			store := &awaitstore.Store{DB: database}

			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer func() {
					cancel()
					synctest.Wait()
				}()

				// 1. Persisted lease -> RecoverWaitLeases rebuilds sleep subscription with exact trigger & handles.
				lease, err := store.Arm(ctx, awaitstore.Lease{
					SessionID:     sessionID,
					ProjectID:     testdbseed.DefaultProjectID,
					ToolCallID:    "call-" + string(trig),
					ProfileID:     "implement",
					UntilComplete: true,
					Deadline:      time.Now().UTC().Add(10 * time.Minute),
					Reason:        "invariant-" + string(trig),
					Conditions:    []awaitstore.Condition{cond},
				})
				testutil.FailErr(t, "arm lease", err)

				deps := busyWaitLoopDeps()
				deps.ProcessState = func(_, handle string) (bool, bool) { return handle == "proc-1", true }
				loop := NewLoopEngine()
				loop.SetDeps(deps)

				testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(ctx, loop.Subscriptions, store))
				if !loop.Waits.IsSleeping(lease.SessionID) {
					t.Fatalf("RecoverWaitLeases did not sleep session for %s", trig)
				}
				triggers := waitSubscriptionForTest(loop.Subscriptions, lease.SessionID)
				if !slices.Contains(triggers, trig) {
					t.Fatalf("RecoverWaitLeases lost trigger %s: got %v", trig, triggers)
				}
				st := loop.Waits.sleep.state(lease.SessionID)
				st.mu.Lock()
				procHandles := append([]string(nil), st.processHandles...)
				workerHandles := append([]string(nil), st.workerHandles...)
				watchHandles := append([]string(nil), st.watchHandles...)
				st.mu.Unlock()
				if trig == WaitTriggerProcessDone && !slices.Contains(procHandles, "proc-1") {
					t.Fatalf("RecoverWaitLeases lost process handle: got %v", procHandles)
				}
				if trig == WaitTriggerNextWorkerDone && !slices.Contains(workerHandles, "worker-1") {
					t.Fatalf("RecoverWaitLeases lost worker handle: got %v", workerHandles)
				}
				if trig == WaitTriggerWatchMatch && !slices.Contains(watchHandles, "watch-1") {
					t.Fatalf("RecoverWaitLeases lost watch handle: got %v", watchHandles)
				}

				// 2. restoreWaitRequest from persisted store preserves condition, trigger, and handles.
				freshLoop := NewLoopEngine()
				freshLoop.SetDeps(deps)
				tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sessionID}}
				var persistedReq waitRequest
				testutil.FailErr(t, "restoreWaitRequest (store)", restoreWaitRequest(ctx, freshLoop.Subscriptions, store, tctx, &persistedReq))
				if !slices.Contains(persistedReq.Triggers, trig) {
					t.Fatalf("restoreWaitRequest(store) lost trigger %s: got %v", trig, persistedReq.Triggers)
				}
				if len(persistedReq.Conditions) != 1 || persistedReq.Conditions[0].Kind != string(trig) {
					t.Fatalf("restoreWaitRequest(store) lost condition %s: got %+v", trig, persistedReq.Conditions)
				}
				if trig == WaitTriggerProcessDone && !slices.Contains(persistedReq.ProcessHandles, "proc-1") {
					t.Fatalf("restoreWaitRequest(store) lost process handle: %+v", persistedReq)
				}
				if trig == WaitTriggerNextWorkerDone && !slices.Contains(persistedReq.WorkerHandles, "worker-1") {
					t.Fatalf("restoreWaitRequest(store) lost worker handle: %+v", persistedReq)
				}
				if trig == WaitTriggerWatchMatch && !slices.Contains(persistedReq.WatchHandles, "watch-1") {
					t.Fatalf("restoreWaitRequest(store) lost watch handle: %+v", persistedReq)
				}

				// 3. restoreWaitRequest against an active runtime subscription: durable-only
				// triggers fall back to the durable store; others restore directly from runtime.
				restoreStore := store
				if !durableOnlyTriggers[trig] {
					restoreStore = nil
				}
				var runtimeReq waitRequest
				testutil.FailErr(t, "restoreWaitRequest (runtime)", restoreWaitRequest(ctx, loop.Subscriptions, restoreStore, tctx, &runtimeReq))
				if !slices.Contains(runtimeReq.Triggers, trig) {
					t.Fatalf("restoreWaitRequest(runtime) lost trigger %s: got %v", trig, runtimeReq.Triggers)
				}
				if trig == WaitTriggerProcessDone && !slices.Contains(runtimeReq.ProcessHandles, "proc-1") {
					t.Fatalf("restoreWaitRequest(runtime) lost process handle: %+v", runtimeReq)
				}
				if trig == WaitTriggerNextWorkerDone && !slices.Contains(runtimeReq.WorkerHandles, "worker-1") {
					t.Fatalf("restoreWaitRequest(runtime) lost worker handle: %+v", runtimeReq)
				}
				if trig == WaitTriggerWatchMatch && !slices.Contains(runtimeReq.WatchHandles, "watch-1") {
					t.Fatalf("restoreWaitRequest(runtime) lost watch handle: %+v", runtimeReq)
				}
			})
		})
	}
}
