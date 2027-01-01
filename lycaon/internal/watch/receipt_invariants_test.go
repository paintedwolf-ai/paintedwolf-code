package watch_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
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
	ws := watch.NewStore(database, clock, watch.ProjectRootAuthority(database))
	ws.SetMatchReceiptMint(repos.Evidence.MintWatchMatchReceiptTx)
	return ws, repos, clock, dataDir
}

func receiptSourceAuthority(t *testing.T, ws *watch.Store) watch.Authority {
	t.Helper()
	root := t.TempDir()
	testdbseed.InsertProjectRootWithID(t, ws.Database(), testdbseed.DefaultProjectID, "repo", root)
	gitDir := filepath.Join(root, ".git")
	testutil.FailErr(t, "initialize refs", os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0700))
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0600))
	testutil.FailErr(t, "write ref", os.WriteFile(filepath.Join(gitDir, "refs", "heads", "main"), []byte(strings.Repeat("a", 40)+"\n"), 0600))
	auth, err := watch.ProjectAuthority(t.Context(), ws.Database(), testdbseed.DefaultProjectID)
	testutil.FailErr(t, "load receipt source grants", err)
	return auth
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

// expectedWatchBlock builds the full Watch observations block from the test's
// own values so tests compare whole rendered text rather than searching substrings.
func expectedWatchBlock(deliveryID string, matches []watch.RecordedMatch) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Watch observations (receipt %s):", deliveryID)
	for _, m := range matches {
		fmt.Fprintf(&b, "\n- [%s] %s [%s/%s]: %s", m.ReceiptHandle, m.Handle, m.SourceKind, m.Outcome, string(m.Evidence))
	}
	return b.String()
}

// TestWatchMatchReceiptInvariantI6 proves I6 across every delivery destination
// and every watch source kind from the watch package's own enumerations.
func TestWatchMatchReceiptInvariantI6(t *testing.T) {
	destinations := watch.ModelDeliveryDestinationsForTest()
	sourceKinds := watch.AllConditionKindsForTest()
	if len(destinations) == 0 || len(sourceKinds) == 0 {
		t.Fatalf("expected non-empty watch enumerations: destinations=%v kinds=%v", destinations, sourceKinds)
	}

	for _, dest := range destinations {
		for _, sourceKind := range sourceKinds {
			t.Run(fmt.Sprintf("%s/%s", dest, sourceKind), func(t *testing.T) {
				ws, repos, clock, _ := newReceiptTestEnv(t)
				sessID := fmt.Sprintf("sess-%s-%s", dest, sourceKind)
				testdbseed.InsertSession(t, ws.Database(), sessID, testdbseed.DefaultProjectID)
				owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: sessID}

				auth := receiptSourceAuthority(t, ws)
				deliveryMode := watch.DeliveryCollect
				if dest == watch.DestinationAmbientWake {
					deliveryMode = watch.DeliveryWake
				}
				cond := testConditionForKind(sourceKind)
				reg, err := ws.Register(t.Context(), watch.RegisterRequest{
					Owner:     owner,
					Authority: auth, Conditions: []awaitstore.Condition{cond},
					Delivery: deliveryMode,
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
					batch, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, inject.WatchDestination{Key: "req-1"})
					testutil.FailErr(t, "reserve collect batch", err)
					if !ok || len(batch.Matches) != 1 {
						t.Fatalf("expected 1 reserved match, got ok=%v matches=%+v", ok, batch.Matches)
					}
					m := batch.Matches[0]
					block := watch.FormatCollectedBatch(batch)
					wantBlock := expectedWatchBlock(batch.DeliveryID, batch.Matches)
					if m.ReceiptHandle == "" || block != wantBlock {
						t.Fatalf("request block mismatch:\n got:\n%s\nwant:\n%s", block, wantBlock)
					}
					verifyLedgerWatchMatch(t, repos, sessID, m.ReceiptHandle, m)

					// Sub-case 2: immediate wait via executeWatchWait.
					reg2, err := ws.Register(t.Context(), watch.RegisterRequest{
						Owner:     owner,
						Authority: auth, Conditions: []awaitstore.Condition{cond},
						Delivery: watch.DeliveryCollect,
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
						WorkerKnown:    func(context.Context, string, string) (bool, error) { return true, nil },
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
					verifyParkedWatchReceipt(t, ws, repos, owner, reg, clock.Now().Add(time.Minute), matchInput)

				case watch.DestinationAmbientWake:
					verifyAmbientWakeReceipt(t, ws, repos, sessID, reg.WatchID, matchInput)
				case watch.DestinationFinalReceipt:
					t.Fatal("final receipts are not a model delivery destination")
				}
			})
		}
	}
}

func verifyParkedWatchReceipt(t *testing.T, ws *watch.Store, repos *store.Repositories, owner watch.Owner, reg watch.RegisterReceipt, deadline time.Time, matchInput watch.MatchInput) {
	t.Helper()
	var wokeWinner awaitstore.Condition
	wokeCalled := false
	ws.SetLeaseWakeHandler(func(_ context.Context, _ awaitstore.Lease, winner awaitstore.Condition) {
		wokeCalled = true
		wokeWinner = winner
	})
	parkRes, err := watch.SelectOrPark(t.Context(), t, ws, watch.SelectRequest{
		Owner:     owner,
		Handles:   []string{reg.Handle},
		AllowPark: true,
		ParkLease: awaitstore.Lease{
			SessionID:     owner.SessionID,
			RootSessionID: owner.SessionID,
			ProjectID:     testdbseed.DefaultProjectID,
			ToolCallID:    "wait-park-1",
			Deadline:      deadline,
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
	// A resumed wait rebuilds citations after checking the durable report.
	raw, err := json.Marshal(wokeWinner)
	testutil.FailErr(t, "store winner", err)
	var restored awaitstore.Condition
	testutil.FailErr(t, "restore winner", json.Unmarshal(raw, &restored))
	for _, damaged := range []string{"{", "{}", "null"} {
		broken := restored
		broken.Report = damaged
		if _, err := ws.PresentWait(t.Context(), owner.SessionID, "", broken); err == nil {
			t.Errorf("presented unreadable watch report %q without its receipts", damaged)
		}
	}
	presented, err := ws.PresentWait(t.Context(), owner.SessionID, "", restored)
	testutil.FailErr(t, "present resumed wait", err)
	handles := presented.ReceiptHandles
	if len(handles) != 1 || len(wokeWinner.ReceiptHandles) != 1 || handles[0] != wokeWinner.ReceiptHandles[0] {
		t.Fatalf("expected 1 receipt handle in lease winner, got %v (report=%s)", handles, wokeWinner.Report)
	}
	wakeText := loopwake.WaitEndedText(presented)
	if !strings.HasPrefix(wakeText, "["+handles[0]+"]\nWait ended: watch_match") {
		t.Fatalf("parked wait wake text missing leading tag:\n%s", wakeText)
	}
	var report struct {
		Matches []watch.RecordedMatch `json:"matches"`
	}
	testutil.FailErr(t, "unmarshal lease report", json.Unmarshal([]byte(wokeWinner.Report), &report))
	verifyLedgerWatchMatch(t, repos, owner.SessionID, handles[0], report.Matches[0])
}

func verifyAmbientWakeReceipt(t *testing.T, ws *watch.Store, repos *store.Repositories, sessID, watchID string, matchInput watch.MatchInput) {
	t.Helper()
	_, inserted, err := ws.RecordMatch(t.Context(), watchID, matchInput, nil)
	testutil.FailErr(t, "record wake match", err)
	if !inserted {
		t.Fatal("wake match was not inserted")
	}
	var dispatchedText string
	ok, err := watch.TryScheduleAmbientWake(t.Context(), ws, sessID, watch.AmbientWakeGate{
		DispatchTurn: func(ctx context.Context, _, submissionID, text string, admission *store.SubmissionAdmission) error {
			dispatchedText = text
			var projectID string
			if err := ws.Database().QueryRowContext(ctx, "SELECT project_id FROM sessions WHERE id=?", sessID).Scan(&projectID); err != nil {
				return err
			}
			_, created, err := repos.Submissions.PutPromptSubmission(ctx, store.PromptSubmission{ID: submissionID, ProjectID: projectID, SessionID: sessID, InputDigest: submissionID, InputJSON: "{}", Origin: store.PromptSubmissionOriginLoopWake, Admission: admission})
			if err != nil || !created {
				return err
			}
			return admission.AfterCommit()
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
	var deliveryID string
	err = ws.Database().QueryRowContext(t.Context(),
		`SELECT delivery_id FROM watch_deliveries WHERE session_id = ? AND destination_kind = 'ambient_wake' AND state = 'committed'`,
		sessID).Scan(&deliveryID)
	testutil.FailErr(t, "load wake delivery id", err)
	ledger, err := repos.Evidence.LoadLedger(t.Context(), sessID)
	testutil.FailErr(t, "load wake ledger", err)
	rec, exists := ledger.Handles[handles[0]]
	if !exists {
		t.Fatalf("wake handle %q missing from ledger", handles[0])
	}
	wantBlock := fmt.Sprintf("Watch observations (receipt %s):\n- [%s] %s", deliveryID, handles[0], strings.Join(rec.Body, "\n"))
	if dispatchedText != wantBlock {
		t.Fatalf("dispatched wake text mismatch:\n got:\n%s\nwant:\n%s", dispatchedText, wantBlock)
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
		owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: sessID}

		reg, err := ws.Register(t.Context(), watch.RegisterRequest{
			Owner:     owner,
			Authority: receiptSourceAuthority(t, ws), Conditions: []awaitstore.Condition{{Kind: "file_change", Root: "repo", Path: "app.go"}},
			Repeat: true,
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
				batch, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, inject.WatchDestination{Key: reqKey})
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
					}
					if wantBlock := expectedWatchBlock(batch.DeliveryID, batch.Matches); block != wantBlock {
						t.Fatalf("seed %d step %d: block mismatch:\n got:\n%s\nwant:\n%s", seed, step, block, wantBlock)
					}
				}
			case 1: // replay same request key
				if !hasReserved {
					continue
				}
				replayed, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, inject.WatchDestination{Key: activeBatch.RequestKey})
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
				ws = watch.NewStore(ws.Database(), clock, watch.ProjectRootAuthority(ws.Database()))
				ws.SetMatchReceiptMint(repos.Evidence.MintWatchMatchReceiptTx)
			case 4: // claim via immediate wait / lease if nothing reserved
				if hasReserved {
					continue
				}
				sel, err := watch.SelectOrPark(t.Context(), t, ws, watch.SelectRequest{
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
			if batch, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, inject.WatchDestination{Key: fmt.Sprintf("req-final-%d", reqCounter)}); err != nil {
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
	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: sessID}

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

	batch, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, inject.WatchDestination{Key: "req-recall-1"})
	testutil.FailErr(t, "reserve", err)
	if !ok || len(batch.Matches) != 1 {
		t.Fatalf("unexpected batch: ok=%v matches=%+v", ok, batch.Matches)
	}
	testutil.FailErr(t, "commit", watch.CommitCollectBatch(t.Context(), ws, sessID, batch.DeliveryID))

	delivered := batch.Matches[0]
	svc := recall.NewService(ws.Database().(db.ReadHandle), dataDir)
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

	// Out-of-scope session in the same project cannot recall another session's watch_match.
	otherSessID := "sess-recall-other"
	testdbseed.InsertSession(t, ws.Database(), otherSessID, testdbseed.DefaultProjectID)
	otherRes, err := svc.Answer(t.Context(), recall.Request{
		Query: "handle:" + delivered.ReceiptHandle,
		Caller: recall.Caller{
			SessionID: otherSessID,
			ProjectID: testdbseed.DefaultProjectID,
		},
		Widen: recall.WidenDefault,
	})
	testutil.FailErr(t, "recall out-of-scope watch_match handle", err)
	if otherRes.Resolution == recall.ResolutionMatched || len(otherRes.Hits) != 0 {
		t.Fatalf("out-of-scope session recalled %s: resolution=%s hits=%+v", delivered.ReceiptHandle, otherRes.Resolution, otherRes.Hits)
	}

	// Tool-produced evidence kinds are not served through the non-tool ledger fallback.
	testutil.FailErr(t, "seed unindexed tool record", repos.Evidence.UpsertEvidenceRecord(t.Context(), sessID, evidence.Record{
		Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Fidelity: evidence.FidelityStructured,
		Path: "a.go", Body: []string{"package main"},
	}))
	toolRes, err := svc.Answer(t.Context(), recall.Request{
		Query: "handle:read#1",
		Caller: recall.Caller{
			SessionID: sessID,
			ProjectID: testdbseed.DefaultProjectID,
		},
		Widen: recall.WidenDefault,
	})
	testutil.FailErr(t, "recall unindexed tool handle", err)
	if toolRes.Resolution == recall.ResolutionMatched || len(toolRes.Hits) != 0 {
		t.Fatalf("non-tool fallback unexpectedly served tool-produced read#1: %+v", toolRes)
	}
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

	batch, ok, err := watch.ReserveCollectBatch(t.Context(), ws, workerOwner, inject.WatchDestination{Key: "worker-req-1"})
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
	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: sessID}

	reg, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner:     owner,
		Authority: receiptSourceAuthority(t, ws), Conditions: []awaitstore.Condition{{Kind: "file_change", Root: "repo", Path: "server.pid"}},
		Repeat: true,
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
	b1, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, inject.WatchDestination{Key: "req-before"})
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
	b2, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, inject.WatchDestination{Key: "req-after"})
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
	b3, ok, err := watch.ReserveCollectBatch(t.Context(), ws, owner, inject.WatchDestination{Key: "req-released"})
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

// TestWatchMatchReceiptMintEmptyHandleAndDamagedCommittedRows proves that an
// empty handle from the mint callback fails the claim transaction, and that
// CommittedWatchMatchHandles returns an error on damaged committed_at or payload_json.
func TestWatchMatchReceiptMintEmptyHandleAndDamagedCommittedRows(t *testing.T) {
	ws, _, clock, _ := newReceiptTestEnv(t)
	sessID := "sess-errors"
	testdbseed.InsertSession(t, ws.Database(), sessID, testdbseed.DefaultProjectID)
	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: sessID}

	// 1. Empty handle from mint must fail ReserveCollectBatch.
	ws.SetMatchReceiptMint(func(context.Context, *sql.Tx, string, string, string) (string, error) {
		return "", nil
	})
	reg, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner:     owner,
		Authority: receiptSourceAuthority(t, ws), Conditions: []awaitstore.Condition{{Kind: "file_change", Root: "repo", Path: "err.go"}},
	})
	testutil.FailErr(t, "register watch", err)
	_, _, err = ws.RecordMatch(t.Context(), reg.WatchID, watch.MatchInput{
		SourceKind:   "file_change",
		OccurrenceID: "occ-empty-handle",
		Outcome:      "changed",
		Evidence:     map[string]any{"path": "err.go"},
	}, nil)
	testutil.FailErr(t, "record match", err)
	if _, _, err := watch.ReserveCollectBatch(t.Context(), ws, owner, inject.WatchDestination{Key: "req-empty-handle"}); err == nil {
		t.Fatal("expected error when mint returns empty handle, got nil")
	}

	// 2. Damaged committed_at in watch_deliveries must return an error.
	_, err = ws.Database().ExecContext(t.Context(), `INSERT INTO watch_deliveries
		(delivery_id, session_id, destination_kind, destination_id, match_ids_json, watch_ids_json, payload_json, state, created_at, committed_at)
		VALUES ('del-bad-ts', ?, 'request', 'req-bad-ts', '[]', '[]', '{"matches":[]}', 'committed', '2026-12-06T17:00:00Z', 'not-a-timestamp')`,
		sessID)
	testutil.FailErr(t, "insert bad timestamp delivery", err)
	if _, err := ws.CommittedWatchMatchHandles(t.Context(), sessID, clock.Now()); err == nil {
		t.Fatal("expected error on unparseable committed_at, got nil")
	}
	_, err = ws.Database().ExecContext(t.Context(), `DELETE FROM watch_deliveries WHERE delivery_id = 'del-bad-ts'`)
	testutil.FailErr(t, "cleanup bad timestamp delivery", err)

	// 3. Malformed payload_json structure (matches is not an array) must return an error.
	_, err = ws.Database().ExecContext(t.Context(), `INSERT INTO watch_deliveries
		(delivery_id, session_id, destination_kind, destination_id, match_ids_json, watch_ids_json, payload_json, state, created_at, committed_at)
		VALUES ('del-bad-payload', ?, 'request', 'req-bad-payload', '[]', '[]', '{"matches":"corrupt"}', 'committed', '2026-12-06T17:00:00Z', '2026-12-06T17:00:00Z')`,
		sessID)
	testutil.FailErr(t, "insert bad payload delivery", err)
	if _, err := ws.CommittedWatchMatchHandles(t.Context(), sessID, time.Time{}); err == nil {
		t.Fatal("expected error on damaged payload_json, got nil")
	}
}
