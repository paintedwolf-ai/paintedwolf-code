package watch_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/session/closeoutevidence"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

func testConditionForKind(kind string) awaitstore.Condition {
	switch kind {
	case "process_done":
		return awaitstore.Condition{Kind: "process_done", Handles: []string{"cmd-1"}}
	case "process_output":
		return awaitstore.Condition{Kind: "process_output", Handle: "cmd-1"}
	case "http_ready":
		return awaitstore.Condition{Kind: "http_ready", URL: "http://127.0.0.1:18080/health", StatusMin: 200, StatusMax: 299}
	case "port_ready":
		return awaitstore.Condition{Kind: "port_ready", Port: 18080}
	case "file_change":
		return awaitstore.Condition{Kind: "file_change", Root: "repo", Path: "main.go"}
	case "git_ref":
		return awaitstore.Condition{Kind: "git_ref", Root: "repo", Ref: "HEAD"}
	case "timer":
		return awaitstore.Condition{Kind: "timer", DelayMS: 60000}
	default:
		return awaitstore.Condition{Kind: kind}
	}
}

func newReceiptTestEnv(t *testing.T) (*watch.Store, *store.Repositories, *testutil.FakeClock, string) {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	dataDir := t.TempDir()
	repos := store.NewSQL(database)
	repos.SetDataDir(dataDir)
	clock := testutil.NewFakeClock(time.Date(2026, 12, 6, 17, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock)
	ws.SetMatchReceiptMint(repos.Evidence.MintWatchMatchReceiptTx)
	return ws, repos, clock, dataDir
}

func verifyLedgerWatchMatch(t *testing.T, repos *store.Repositories, sessionID, handle string, delivered watch.RecordedMatch) {
	t.Helper()
	ledger, err := repos.Evidence.LoadLedger(t.Context(), sessionID)
	testutil.FailErr(t, "load session ledger", err)
	rec, ok := ledger.Handles[handle]
	if !ok {
		t.Fatalf("handle %q missing from ledger of session %q (have %v)", handle, sessionID, evidence.HandlesSorted(ledger))
	}
	if rec.Kind != evidence.KindWatchMatch {
		t.Fatalf("record kind = %q, want %q", rec.Kind, evidence.KindWatchMatch)
	}
	if rec.Shape != evidence.ShapeStructuredEvent {
		t.Fatalf("record shape = %q, want %q", rec.Shape, evidence.ShapeStructuredEvent)
	}
	if rec.Fidelity != evidence.FidelityStructured {
		t.Fatalf("record fidelity = %q, want %q", rec.Fidelity, evidence.FidelityStructured)
	}
	if rec.Path != "" {
		t.Fatalf("record path = %q, want empty", rec.Path)
	}
	wantBody := watch.FormatDeliveredMatch(delivered)
	gotBody := strings.Join(rec.Body, "\n")
	if gotBody != wantBody {
		t.Fatalf("ledger body mismatch:\n got: %s\nwant: %s", gotBody, wantBody)
	}
}

// TestWatchMatchReceiptInvariantI6 proves I6 across every delivery destination
// and every watch source kind from the watch package's own enumerations.
func TestWatchMatchReceiptInvariantI6(t *testing.T) {
	destinations := watch.ModelDeliveryDestinations()
	sourceKinds := watch.AllConditionKinds()
	if len(destinations) == 0 || len(sourceKinds) == 0 {
		t.Fatalf("expected non-empty watch enumerations: destinations=%v kinds=%v", destinations, sourceKinds)
	}

	for _, dest := range destinations {
		for _, sourceKind := range sourceKinds {
			t.Run(fmt.Sprintf("%s/%s", dest, sourceKind), func(t *testing.T) {
				ws, repos, clock, _ := newReceiptTestEnv(t)
				sessID := fmt.Sprintf("sess-%s-%s", dest, sourceKind)
				testdbseed.InsertSession(t, ws.Database(), sessID, testdbseed.DefaultProjectID)
				owner := watch.Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: sessID}

				deliveryMode := watch.DeliveryCollect
				if dest == watch.DestinationAmbientWake {
					deliveryMode = watch.DeliveryWake
				}
				cond := testConditionForKind(sourceKind)
				reg, err := ws.Register(t.Context(), watch.RegisterRequest{
					Owner:      owner,
					Conditions: []awaitstore.Condition{cond},
					Delivery:   deliveryMode,
				})
				testutil.FailErr(t, "register watch", err)

				matchInput := watch.MatchInput{
					SourceKind:   sourceKind,
					OccurrenceID: fmt.Sprintf("occ:%s:%s:1", dest, sourceKind),
					Outcome:      "matched",
					Evidence:     map[string]any{"kind": sourceKind, "detail": "observed-" + string(dest)},
				}

				switch dest {
				case watch.DestinationRequest:
					// Sub-case 1: request block via ReserveCollectBatch + FormatCollectedBatch.
					_, inserted, err := ws.RecordMatch(t.Context(), reg.WatchID, matchInput, nil)
					testutil.FailErr(t, "record request-block match", err)
					if !inserted {
						t.Fatal("match was not inserted")
					}
					batch, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, "req-1")
					testutil.FailErr(t, "reserve collect batch", err)
					if !ok || len(batch.Matches) != 1 {
						t.Fatalf("expected 1 reserved match, got ok=%v matches=%+v", ok, batch.Matches)
					}
					m := batch.Matches[0]
					block := watch.FormatCollectedBatch(batch)
					wantLine := fmt.Sprintf("- [%s] %s", m.ReceiptHandle, watch.FormatDeliveredMatch(m))
					if m.ReceiptHandle == "" || !strings.Contains(block, wantLine) {
						t.Fatalf("request block missing tagged line %q:\n%s", wantLine, block)
					}
					verifyLedgerWatchMatch(t, repos, sessID, m.ReceiptHandle, m)

					// Sub-case 2: immediate wait via executeWatchWait.
					reg2, err := ws.Register(t.Context(), watch.RegisterRequest{
						Owner:      owner,
						Conditions: []awaitstore.Condition{cond},
						Delivery:   watch.DeliveryCollect,
					})
					testutil.FailErr(t, "register watch 2", err)
					_, inserted, err = ws.RecordMatch(t.Context(), reg2.WatchID, watch.MatchInput{
						SourceKind:   sourceKind,
						OccurrenceID: fmt.Sprintf("occ:wait:%s:2", sourceKind),
						Outcome:      "matched",
						Evidence:     map[string]any{"kind": sourceKind, "detail": "immediate-wait"},
					}, nil)
					testutil.FailErr(t, "record immediate-wait match", err)
					if !inserted {
						t.Fatal("immediate-wait match was not inserted")
					}

					loop := loopwake.NewLoopEngine()
					t.Cleanup(func() { loop.ForgetSession(context.Background(), sessID) })
					toolReg := tools.NewDefaultRegistry()
					testutil.FailErr(t, "register wait tool", loopwake.RegisterWaitTool(toolReg, loop.Subscriptions, loopwake.WaitToolDeps{
						Store:   &awaitstore.Store{DB: ws.Database()},
						Watches: ws,
						ProfileConditions: map[string]map[string]bool{
							"implement": {"watch_match": true},
						},
						RuntimeContext: t.Context(),
						WorkerKnown:    func(context.Context, string, string) bool { return true },
					}))
					invoker, _ := toolReg.Definition("wait")
					outCap := &tools.ToolInvocationOut{}
					rawWait, err := invoker.Handler(t.Context(), map[string]any{
						"conditions": []any{map[string]any{"kind": "watch_match", "handles": []any{reg2.Handle}}},
					}, tools.ToolContext{
						Identity: tools.InvocationIdentity{
							SessionID: sessID, ProjectID: testdbseed.DefaultProjectID,
							ToolCallID: "wait-imm-1", Agent: "implement",
						},
						Effects: tools.InvocationEffects{Out: outCap},
					})
					testutil.FailErr(t, "invoke immediate wait", err)
					if len(outCap.SourceDeliveries) != 1 {
						t.Fatalf("expected 1 SourceDeliveryTag on immediate wait, got %+v", outCap.SourceDeliveries)
					}
					waitHandle := outCap.SourceDeliveries[0].Handle
					if !strings.HasPrefix(rawWait, "["+waitHandle+"]\n") {
						t.Fatalf("immediate wait output did not lead with [%s]:\n%s", waitHandle, rawWait)
					}
					jsonPayload := strings.TrimPrefix(rawWait, "["+waitHandle+"]\n")
					var waitRes loopwake.WaitToolResult
					testutil.FailErr(t, "unmarshal wait result", json.Unmarshal([]byte(jsonPayload), &waitRes))
					var report struct {
						Matches []watch.RecordedMatch `json:"matches"`
					}
					testutil.FailErr(t, "unmarshal wait winner report", json.Unmarshal([]byte(waitRes.Conditions[0].Report), &report))
					if len(report.Matches) != 1 || report.Matches[0].ReceiptHandle != waitHandle {
						t.Fatalf("unexpected wait report matches: %+v", report.Matches)
					}
					verifyLedgerWatchMatch(t, repos, sessID, waitHandle, report.Matches[0])

				case watch.DestinationLease:
					var wokeWinner awaitstore.Condition
					wokeCalled := false
					ws.SetLeaseWakeHandler(func(_ context.Context, _ awaitstore.Lease, winner awaitstore.Condition) {
						wokeCalled = true
						wokeWinner = winner
					})
					parkRes, err := ws.SelectOrPark(t.Context(), watch.SelectRequest{
						Owner:     owner,
						Handles:   []string{reg.Handle},
						AllowPark: true,
						ParkLease: awaitstore.Lease{
							SessionID:     sessID,
							RootSessionID: sessID,
							ProjectID:     testdbseed.DefaultProjectID,
							ToolCallID:    "wait-park-1",
							Deadline:      clock.Now().Add(time.Minute),
							Conditions:    []awaitstore.Condition{{Kind: watch.ConditionWatchMatch, Handles: []string{reg.Handle}}},
						},
					})
					testutil.FailErr(t, "park lease", err)
					if !parkRes.Parked {
						t.Fatal("expected wait to park")
					}
					_, inserted, err := ws.RecordMatch(t.Context(), reg.WatchID, matchInput, nil)
					testutil.FailErr(t, "record match settling lease", err)
					if !inserted || !wokeCalled {
						t.Fatalf("expected lease wake on match: inserted=%v woke=%v", inserted, wokeCalled)
					}
					handles := watch.WinnerMatchReceiptHandles(wokeWinner.Report)
					if len(handles) != 1 {
						t.Fatalf("expected 1 receipt handle in lease winner, got %v (report=%s)", handles, wokeWinner.Report)
					}
					wakeText := loopwake.WaitEndedText(wokeWinner)
					if !strings.HasPrefix(wakeText, "["+handles[0]+"]\nWait ended: watch_match") {
						t.Fatalf("parked wait wake text missing leading tag:\n%s", wakeText)
					}
					var report struct {
						Matches []watch.RecordedMatch `json:"matches"`
					}
					testutil.FailErr(t, "unmarshal lease report", json.Unmarshal([]byte(wokeWinner.Report), &report))
					verifyLedgerWatchMatch(t, repos, sessID, handles[0], report.Matches[0])

				case watch.DestinationAmbientWake:
					_, inserted, err := ws.RecordMatch(t.Context(), reg.WatchID, matchInput, nil)
					testutil.FailErr(t, "record wake match", err)
					if !inserted {
						t.Fatal("wake match was not inserted")
					}
					var dispatchedText string
					ok, err := watch.TryScheduleAmbientWake(t.Context(), ws, sessID, watch.AmbientWakeGate{
						DispatchTurn: func(_ context.Context, _, _, text string, onAdmitted func() error) error {
							dispatchedText = text
							return onAdmitted()
						},
					})
					testutil.FailErr(t, "schedule ambient wake", err)
					if !ok {
						t.Fatal("expected ambient wake to dispatch")
					}
					handles, err := ws.CommittedWatchMatchHandles(t.Context(), sessID, time.Time{})
					testutil.FailErr(t, "list committed wake handles", err)
					if len(handles) != 1 {
						t.Fatalf("expected 1 committed wake handle, got %v", handles)
					}
					wantPrefix := fmt.Sprintf("- [%s] %s [%s/matched]:", handles[0], reg.Handle, sourceKind)
					if !strings.Contains(dispatchedText, wantPrefix) {
						t.Fatalf("ambient wake text missing %q:\n%s", wantPrefix, dispatchedText)
					}
					ledger, err := repos.Evidence.LoadLedger(t.Context(), sessID)
					testutil.FailErr(t, "load wake ledger", err)
					rec, exists := ledger.Handles[handles[0]]
					if !exists {
						t.Fatalf("wake handle %q missing from ledger", handles[0])
					}
					wantLine := fmt.Sprintf("- [%s] %s", handles[0], strings.Join(rec.Body, "\n"))
					if !strings.Contains(dispatchedText, wantLine) {
						t.Fatalf("dispatched wake text did not match ledger body:\nwant line: %s\ngot:\n%s", wantLine, dispatchedText)
					}
				}
			})
		}
	}
}

// TestWatchMatchReceiptInvariantI7 proves I7 over generated sequences of
// reserve, release, re-reserve, replay, restart, commit, and lease claim:
// each match has exactly one ledger record and every showing carries the same handle.
func TestWatchMatchReceiptInvariantI7(t *testing.T) {
	for seed := int64(1); seed <= 32; seed++ {
		rng := rand.New(rand.NewSource(seed))
		ws, repos, clock, _ := newReceiptTestEnv(t)
		sessID := fmt.Sprintf("sess-i7-%d", seed)
		testdbseed.InsertSession(t, ws.Database(), sessID, testdbseed.DefaultProjectID)
		owner := watch.Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: sessID}

		reg, err := ws.Register(t.Context(), watch.RegisterRequest{
			Owner:      owner,
			Conditions: []awaitstore.Condition{{Kind: "file_change", Root: "repo", Path: "app.go"}},
			Repeat:     true,
		})
		testutil.FailErr(t, "register repeating watch", err)

		numMatches := 1 + rng.Intn(3)
		for i := 0; i < numMatches; i++ {
			_, inserted, err := ws.RecordMatch(t.Context(), reg.WatchID, watch.MatchInput{
				SourceKind:   "file_change",
				OccurrenceID: fmt.Sprintf("occ-seed-%d-%d", seed, i),
				Outcome:      "changed",
				Evidence:     map[string]any{"path": "app.go", "seq": i + 1},
			}, nil)
			testutil.FailErr(t, "record match", err)
			if !inserted {
				t.Fatalf("seed %d match %d not inserted", seed, i)
			}
		}

		seenHandleByMatch := map[string]string{}
		var activeBatch watch.CollectedBatch
		hasReserved := false
		reqCounter := 0

		steps := 10 + rng.Intn(10)
		for step := 0; step < steps; step++ {
			op := rng.Intn(6)
			switch op {
			case 0: // reserve with fresh request key
				if hasReserved {
					continue
				}
				reqCounter++
				reqKey := fmt.Sprintf("req-%d-%d", seed, reqCounter)
				batch, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, reqKey)
				testutil.FailErr(t, "reserve", err)
				if ok {
					activeBatch = batch
					hasReserved = true
					block := watch.FormatCollectedBatch(batch)
					for _, m := range batch.Matches {
						if m.ReceiptHandle == "" {
							t.Fatalf("seed %d step %d: empty receipt_handle", seed, step)
						}
						if prev, exists := seenHandleByMatch[m.MatchID]; exists && prev != m.ReceiptHandle {
							t.Fatalf("seed %d step %d: match %s changed handle %q -> %q", seed, step, m.MatchID, prev, m.ReceiptHandle)
						}
						seenHandleByMatch[m.MatchID] = m.ReceiptHandle
						if !strings.Contains(block, "["+m.ReceiptHandle+"]") {
							t.Fatalf("seed %d step %d: block missing [%s]", seed, step, m.ReceiptHandle)
						}
					}
				}
			case 1: // replay same request key
				if !hasReserved {
					continue
				}
				replayed, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, activeBatch.RequestKey)
				testutil.FailErr(t, "replay reserve", err)
				if !ok || len(replayed.Matches) != len(activeBatch.Matches) {
					t.Fatalf("seed %d step %d: replay mismatch", seed, step)
				}
				for i, m := range replayed.Matches {
					if m.ReceiptHandle != activeBatch.Matches[i].ReceiptHandle {
						t.Fatalf("seed %d step %d: replay handle %q != %q", seed, step, m.ReceiptHandle, activeBatch.Matches[i].ReceiptHandle)
					}
				}
			case 2: // release reserved batch
				if !hasReserved {
					continue
				}
				testutil.FailErr(t, "release", watch.ReleaseCollectBatch(t.Context(), ws, sessID, activeBatch.DeliveryID))
				hasReserved = false
			case 3: // restart store against same DB
				ws = watch.NewStore(ws.Database(), clock)
				ws.SetMatchReceiptMint(repos.Evidence.MintWatchMatchReceiptTx)
			case 4: // claim via immediate wait / lease if nothing reserved
				if hasReserved {
					continue
				}
				sel, err := ws.SelectOrPark(t.Context(), watch.SelectRequest{
					Owner:     owner,
					Handles:   []string{reg.Handle},
					AllowPark: false,
					ParkLease: awaitstore.Lease{ToolCallID: fmt.Sprintf("wait-%d-%d", seed, step)},
				})
				testutil.FailErr(t, "select immediate", err)
				for _, m := range sel.Matches {
					if prev, exists := seenHandleByMatch[m.MatchID]; exists && prev != m.ReceiptHandle {
						t.Fatalf("seed %d step %d: select handle %q != %q", seed, step, m.ReceiptHandle, prev)
					}
					seenHandleByMatch[m.MatchID] = m.ReceiptHandle
				}
			case 5: // commit reserved batch
				if !hasReserved {
					continue
				}
				testutil.FailErr(t, "commit", watch.CommitCollectBatch(t.Context(), ws, sessID, activeBatch.DeliveryID))
				hasReserved = false
			}
		}

		// Finish by committing any remaining reserved or pending matches.
		if hasReserved {
			testutil.FailErr(t, "final commit", watch.CommitCollectBatch(t.Context(), ws, sessID, activeBatch.DeliveryID))
		} else {
			reqCounter++
			if batch, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, fmt.Sprintf("req-final-%d", reqCounter)); err != nil {
				t.Fatalf("final reserve: %v", err)
			} else if ok {
				for _, m := range batch.Matches {
					if prev, exists := seenHandleByMatch[m.MatchID]; exists && prev != m.ReceiptHandle {
						t.Fatalf("seed %d final reserve: handle %q != %q", seed, m.ReceiptHandle, prev)
					}
					seenHandleByMatch[m.MatchID] = m.ReceiptHandle
				}
				testutil.FailErr(t, "final commit 2", watch.CommitCollectBatch(t.Context(), ws, sessID, batch.DeliveryID))
			}
		}

		var ledgerCount int
		err = ws.Database().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM evidence_records WHERE session_id = ? AND kind = ?`,
			sessID, evidence.KindWatchMatch).Scan(&ledgerCount)
		testutil.FailErr(t, "count watch_match records", err)
		if ledgerCount != numMatches {
			t.Fatalf("seed %d: watch_match ledger records = %d, want exactly %d", seed, ledgerCount, numMatches)
		}
	}
}

// TestWatchMatchReceiptRecallAfterBlockLeavesPrompt proves that recall serves
// a watch_match receipt by handle after the host block has left the prompt.
func TestWatchMatchReceiptRecallAfterBlockLeavesPrompt(t *testing.T) {
	ws, repos, _, dataDir := newReceiptTestEnv(t)
	sessID := "sess-recall-watch"
	testdbseed.InsertSession(t, ws.Database(), sessID, testdbseed.DefaultProjectID)
	owner := watch.Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: sessID}

	reg, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"cmd-stop"}}},
	})
	testutil.FailErr(t, "register watch", err)

	_, inserted, err := ws.RecordMatch(t.Context(), reg.WatchID, watch.MatchInput{
		SourceKind:   "process_done",
		OccurrenceID: "process_done:cmd-stop",
		Outcome:      "failed",
		Evidence:     map[string]any{"excerpt": "termination=stopped_by_agent exit_code=130"},
	}, nil)
	testutil.FailErr(t, "record match", err)
	if !inserted {
		t.Fatal("match not inserted")
	}

	batch, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, "req-recall-1")
	testutil.FailErr(t, "reserve", err)
	if !ok || len(batch.Matches) != 1 {
		t.Fatalf("unexpected batch: ok=%v matches=%+v", ok, batch.Matches)
	}
	testutil.FailErr(t, "commit", watch.CommitCollectBatch(t.Context(), ws, sessID, batch.DeliveryID))

	delivered := batch.Matches[0]
	svc := recall.NewService(ws.Database(), dataDir)
	res, err := svc.Answer(t.Context(), recall.Request{
		Query: "handle:" + delivered.ReceiptHandle,
		Caller: recall.Caller{
			SessionID: sessID,
			ProjectID: testdbseed.DefaultProjectID,
		},
		Widen: recall.WidenDefault,
	})
	testutil.FailErr(t, "recall watch_match handle", err)
	if res.Resolution != recall.ResolutionMatched || len(res.Hits) != 1 {
		t.Fatalf("recall did not resolve %s: resolution=%s hits=%+v", delivered.ReceiptHandle, res.Resolution, res.Hits)
	}
	wantBody := []string{watch.FormatDeliveredMatch(delivered)}
	if res.Hits[0].Handle != delivered.ReceiptHandle || !reflect.DeepEqual(res.Hits[0].Body, wantBody) {
		t.Fatalf("recall hit mismatch: handle=%q body=%v, want handle=%q body=%v",
			res.Hits[0].Handle, res.Hits[0].Body, delivered.ReceiptHandle, wantBody)
	}
	_ = repos
}

// TestWatchMatchReceiptMintsInWorkerChildSession verifies that a worker's watch
// mints in the worker's child session ledger (the ledger audited for worker closeout),
// not in the parent session's ledger.
func TestWatchMatchReceiptMintsInWorkerChildSession(t *testing.T) {
	ws, repos, _, _ := newReceiptTestEnv(t)
	parentID := "sess-parent-worker-watch"
	childID := "sess-child-worker-watch"
	jobID := "job-worker-watch-1"
	testdbseed.InsertSession(t, ws.Database(), parentID, testdbseed.DefaultProjectID)
	_, err := ws.Database().ExecContext(t.Context(),
		`INSERT INTO sessions (id, project_id, parent_session_id, root_session_id, owner_person_id, posture, title, status, created_at, updated_at, activity_at)
		 SELECT ?, project_id, id, id, owner_person_id, posture, 'worker child', status, created_at, updated_at, activity_at FROM sessions WHERE id = ?`,
		childID, parentID)
	testutil.FailErr(t, "insert worker child session", err)
	_, err = ws.Database().ExecContext(t.Context(),
		`INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		 VALUES (?, ?, ?, ?, 'implementer', 'running', 'check build', 'check build', '2026-12-06T17:00:00Z')`,
		jobID, testdbseed.DefaultProjectID, parentID, childID)
	testutil.FailErr(t, "seed worker job", err)

	workerOwner := watch.Owner{
		Kind:        watch.OwnerJob,
		ProjectID:   testdbseed.DefaultProjectID,
		SessionID:   childID,
		WorkerJobID: jobID,
	}
	reg, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner:      workerOwner,
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"worker-cmd-1"}}},
	})
	testutil.FailErr(t, "register worker watch", err)

	_, inserted, err := ws.RecordMatch(t.Context(), reg.WatchID, watch.MatchInput{
		SourceKind:   "process_done",
		OccurrenceID: "process_done:worker-cmd-1",
		Outcome:      "completed",
		Evidence:     map[string]any{"exit_code": 0},
	}, nil)
	testutil.FailErr(t, "record worker match", err)
	if !inserted {
		t.Fatal("worker match not inserted")
	}

	batch, ok, err := watch.ReserveCollectBatch(t.Context(), ws, workerOwner, "worker-req-1")
	testutil.FailErr(t, "reserve worker batch", err)
	if !ok || len(batch.Matches) != 1 {
		t.Fatalf("unexpected worker batch: ok=%v matches=%+v", ok, batch.Matches)
	}
	testutil.FailErr(t, "commit worker batch", watch.CommitCollectBatch(t.Context(), ws, childID, batch.DeliveryID))

	handle := batch.Matches[0].ReceiptHandle
	verifyLedgerWatchMatch(t, repos, childID, handle, batch.Matches[0])

	parentLedger, err := repos.Evidence.LoadLedger(t.Context(), parentID)
	testutil.FailErr(t, "load parent ledger", err)
	if _, leaked := parentLedger.Handles[handle]; leaked {
		t.Fatalf("worker watch receipt %q leaked into parent session ledger", handle)
	}
	childHandles, err := ws.CommittedWatchMatchHandles(t.Context(), childID, time.Time{})
	testutil.FailErr(t, "worker committed handles", err)
	if !reflect.DeepEqual(childHandles, []string{handle}) {
		t.Fatalf("child committed handles = %v, want [%s]", childHandles, handle)
	}
}

// TestWatchMatchReceiptInvariantI8AndTracedCloseout proves I8:
// - a receipt delivered at or after the user-intent boundary is a current observation
// - one delivered before it is not, unless the reply cites it
// - an uncommitted (released) delivery is never a current observation
// - a closeout citing [watch_match#N] is stored as traced, and a line coordinate is rejected.
func TestWatchMatchReceiptInvariantI8AndTracedCloseout(t *testing.T) {
	ws, repos, clock, _ := newReceiptTestEnv(t)
	sessID := "sess-i8-currency"
	testdbseed.InsertSession(t, ws.Database(), sessID, testdbseed.DefaultProjectID)
	owner := watch.Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: sessID}

	reg, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: "file_change", Root: "repo", Path: "server.pid"}},
		Repeat:     true,
	})
	testutil.FailErr(t, "register watch", err)

	// Match 1 committed BEFORE user-intent boundary.
	tBefore := clock.Now()
	_, _, err = ws.RecordMatch(t.Context(), reg.WatchID, watch.MatchInput{
		SourceKind:   "process_done",
		OccurrenceID: "occ-before",
		Outcome:      "failed",
		Evidence:     map[string]any{"exit_code": 1},
	}, nil)
	testutil.FailErr(t, "record match 1", err)
	b1, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, "req-before")
	testutil.FailErr(t, "reserve match 1", err)
	if !ok {
		t.Fatal("match 1 not reserved")
	}
	testutil.FailErr(t, "commit match 1", watch.CommitCollectBatch(t.Context(), ws, sessID, b1.DeliveryID))
	hBefore := b1.Matches[0].ReceiptHandle

	// User-intent boundary arrives later.
	clock.Advance(10 * time.Second)
	tIntent := clock.Now()

	// Match 2 committed AT/AFTER user-intent boundary.
	clock.Advance(2 * time.Second)
	_, _, err = ws.RecordMatch(t.Context(), reg.WatchID, watch.MatchInput{
		SourceKind:   "process_done",
		OccurrenceID: "occ-after",
		Outcome:      "failed",
		Evidence:     map[string]any{"exit_code": 130, "termination": "stopped_by_agent"},
	}, nil)
	testutil.FailErr(t, "record match 2", err)
	b2, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, "req-after")
	testutil.FailErr(t, "reserve match 2", err)
	if !ok {
		t.Fatal("match 2 not reserved")
	}
	testutil.FailErr(t, "commit match 2", watch.CommitCollectBatch(t.Context(), ws, sessID, b2.DeliveryID))
	hAfter := b2.Matches[0].ReceiptHandle

	// Match 3 reserved then RELEASED (never committed) — must never be current.
	clock.Advance(2 * time.Second)
	_, _, err = ws.RecordMatch(t.Context(), reg.WatchID, watch.MatchInput{
		SourceKind:   "process_done",
		OccurrenceID: "occ-released",
		Outcome:      "failed",
		Evidence:     map[string]any{"exit_code": 2},
	}, nil)
	testutil.FailErr(t, "record match 3", err)
	b3, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, "req-released")
	testutil.FailErr(t, "reserve match 3", err)
	if !ok {
		t.Fatal("match 3 not reserved")
	}
	hReleased := b3.Matches[0].ReceiptHandle
	testutil.FailErr(t, "release match 3", watch.ReleaseCollectBatch(t.Context(), ws, sessID, b3.DeliveryID))

	ceSvc := closeoutevidence.New(repos.Sessions, repos.Evidence)
	ceSvc.SetWatchMatches(ws)

	history := []api.Message{
		{ID: "u-prev", Role: api.MessageRoleUser, Content: "start server", CreatedAt: tBefore.Add(-time.Second)},
		{ID: "u-curr", Role: api.MessageRoleUser, Content: "check server", CreatedAt: tIntent},
	}

	ev, err := guidance.UnionCloseoutEvidence(t.Context(), ceSvc, sessID, history)
	testutil.FailErr(t, "union closeout evidence", err)

	// Uncited sample must include only hAfter (not hBefore, not hReleased).
	sampled, _ := ev.BindCurrentSample(guidance.CoordinatorCompletionReport{Synthesis: "Server status checked."}, evidence.CitationRoots{})
	gotSampled := make([]string, 0, len(sampled.CitedEvidence))
	for _, c := range sampled.CitedEvidence {
		gotSampled = append(gotSampled, c.Evidence)
	}
	if !reflect.DeepEqual(gotSampled, []string{hAfter}) {
		t.Fatalf("BindCurrentSample handles = %v, want [%s] (hBefore=%s, hReleased=%s)", gotSampled, hAfter, hBefore, hReleased)
	}

	// WatchObservations is true because hAfter committed at/after user-intent boundary,
	// so an uncited closeout requires citations (not evidence-optional).
	if !ev.WatchObservations {
		t.Fatal("expected WatchObservations=true for current-turn committed watch_match")
	}
	sess := &api.Session{ID: sessID}
	uncitedDraft := guidance.ParseCloseoutDraft("The old server has stopped.", citationmd.Options{})
	uncitedVerdict, err := guard.EvaluateCoordinatorCloseoutGrounding(t.Context(), ceSvc, sess, history, "implement_investigate", uncitedDraft, evidence.CitationRoots{})
	testutil.FailErr(t, "evaluate uncited closeout", err)
	if !uncitedVerdict.CitationsRequired {
		t.Fatalf("expected CitationsRequired=true when current-turn watch_match exists, got %+v", uncitedVerdict)
	}

	// Citing the current-turn receipt [watch_match#2] stores the closeout as traced.
	draftCurrent := guidance.ParseCloseoutDraft(fmt.Sprintf("The old server has stopped [%s].", hAfter), citationmd.Options{})
	verdictCurrent, err := guard.EvaluateCoordinatorCloseoutGrounding(t.Context(), ceSvc, sess, history, "implement_investigate", draftCurrent, evidence.CitationRoots{})
	testutil.FailErr(t, "evaluate current-turn watch_match closeout", err)
	if verdictCurrent.Code != "" || verdictCurrent.CitationsRequired || verdictCurrent.Grounding == nil || !verdictCurrent.Grounding.Traced || verdictCurrent.Grounding.EvidenceOptional {
		t.Fatalf("expected traced closeout citing %s, got %+v", hAfter, verdictCurrent)
	}
	if len(verdictCurrent.Grounding.CitedEvidence) != 1 || verdictCurrent.Grounding.CitedEvidence[0].Handle != hAfter {
		t.Fatalf("cited evidence = %+v, want [%s]", verdictCurrent.Grounding.CitedEvidence, hAfter)
	}
	if presented := guidance.PresentCloseoutMarkdown(draftCurrent, verdictCurrent.Resolved); presented != "The old server has stopped." {
		t.Fatalf("presented text = %q, want %q", presented, "The old server has stopped.")
	}

	// Citing the earlier-turn receipt [watch_match#1] explicitly is also traced.
	draftEarlier := guidance.ParseCloseoutDraft(fmt.Sprintf("Earlier stop recorded [%s].", hBefore), citationmd.Options{})
	verdictEarlier, err := guard.EvaluateCoordinatorCloseoutGrounding(t.Context(), ceSvc, sess, history, "implement_investigate", draftEarlier, evidence.CitationRoots{})
	testutil.FailErr(t, "evaluate earlier watch_match closeout", err)
	if verdictEarlier.Code != "" || verdictEarlier.Grounding == nil || !verdictEarlier.Grounding.Traced {
		t.Fatalf("expected traced closeout citing earlier %s, got %+v", hBefore, verdictEarlier)
	}

	// Line coordinate on watch_match is rejected (supports no line coordinate).
	draftCoord := guidance.ParseCloseoutDraft(fmt.Sprintf("Stopped at line 12 [%s:12].", hAfter), citationmd.Options{})
	verdictCoord, err := guard.EvaluateCoordinatorCloseoutGrounding(t.Context(), ceSvc, sess, history, "implement_investigate", draftCoord, evidence.CitationRoots{})
	testutil.FailErr(t, "evaluate watch_match line coordinate", err)
	if verdictCoord.Code == "" || !verdictCoord.CitationUnverifiable {
		t.Fatalf("expected line coordinate on %s to be rejected as unverifiable, got %+v", hAfter, verdictCoord)
	}
}

// TestWatchMatchReceiptRenderExamples exercises and logs one rendered request block
// and one rendered immediate wait result with [watch_match#...] tags.
func TestWatchMatchReceiptRenderExamples(t *testing.T) {
	ws, _, _, _ := newReceiptTestEnv(t)
	sessID := "sess-renders"
	testdbseed.InsertSession(t, ws.Database(), sessID, testdbseed.DefaultProjectID)
	owner := watch.Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: sessID}

	reg1, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"srv-old"}}},
	})
	testutil.FailErr(t, "register watch 1", err)
	_, _, err = ws.RecordMatch(t.Context(), reg1.WatchID, watch.MatchInput{
		SourceKind:   "process_done",
		OccurrenceID: "process_done:srv-old",
		Outcome:      "failed",
		Evidence:     map[string]any{"excerpt": "termination=stopped_by_agent exit_code=130"},
	}, nil)
	testutil.FailErr(t, "record match 1", err)
	batch, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, "req-render-1")
	testutil.FailErr(t, "reserve render batch", err)
	if !ok {
		t.Fatal("render batch not reserved")
	}
	reqBlock := watch.FormatCollectedBatch(batch)
	if !strings.Contains(reqBlock, "- [watch_match#1] watch-1 [process_done/failed]:") {
		t.Fatalf("unexpected rendered request block:\n%s", reqBlock)
	}

	reg2, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: "file_change", Root: "repo", Path: "server.go"}},
	})
	testutil.FailErr(t, "register watch 2", err)
	_, _, err = ws.RecordMatch(t.Context(), reg2.WatchID, watch.MatchInput{
		SourceKind:   "file_change",
		OccurrenceID: "file_change:server.go:1",
		Outcome:      "changed",
		Evidence:     map[string]any{"root": "repo", "path": "server.go"},
	}, nil)
	testutil.FailErr(t, "record match 2", err)

	loop := loopwake.NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(context.Background(), sessID) })
	toolReg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register wait tool", loopwake.RegisterWaitTool(toolReg, loop.Subscriptions, loopwake.WaitToolDeps{
		Store:   &awaitstore.Store{DB: ws.Database()},
		Watches: ws,
		ProfileConditions: map[string]map[string]bool{
			"implement": {"watch_match": true},
		},
		RuntimeContext: t.Context(),
		WorkerKnown:    func(context.Context, string, string) bool { return true },
	}))
	invoker, _ := toolReg.Definition("wait")
	outCap := &tools.ToolInvocationOut{}
	waitResult, err := invoker.Handler(t.Context(), map[string]any{
		"conditions": []any{map[string]any{"kind": "watch_match", "handles": []any{reg2.Handle}}},
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID: sessID, ProjectID: testdbseed.DefaultProjectID,
			ToolCallID: "call-wait-render", Agent: "implement",
		},
		Effects: tools.InvocationEffects{Out: outCap},
	})
	testutil.FailErr(t, "invoke wait render", err)
	if !strings.HasPrefix(waitResult, "[watch_match#2]\n") {
		t.Fatalf("unexpected rendered wait result:\n%s", waitResult)
	}

	t.Logf("RENDERED_REQUEST_BLOCK:\n%s", reqBlock)
	t.Logf("RENDERED_WAIT_RESULT:\n%s", waitResult)
}
