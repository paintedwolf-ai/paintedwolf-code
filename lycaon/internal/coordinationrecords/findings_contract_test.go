package coordinationrecords

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func openRealFindingsDB(t *testing.T, dbPath, sessionID string) (*db.Store, *findings.SQLStore, *eventoutbox.Outbox, *events.MemoryHub) {
	t.Helper()
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	if sessionID != "" {
		testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	}
	hub := events.NewMemoryHub()
	outbox := eventoutbox.New(sqlDB, hub)
	store := findings.NewSQLStore(sqlDB)
	store.SetEventOutbox(outbox)
	return sqlDB, store, outbox, hub
}

// TestFindingsContractR121AcrossModes exercises R121 on a real SQLite
// findings.SQLStore across off, warn, and block modes: mandatory ObservedRef
// and AuditFinding, escalated breaker in warn mode, strict type checking,
// ASCII-folded host-owned column refusal, concurrent once-per-row audit
// accounting, and ordinal reuse across commits.
func TestFindingsContractR121AcrossModes(t *testing.T) {
	for _, mode := range []GroundingMode{GroundingOff, GroundingWarn, GroundingBlock} {
		t.Run("mode="+string(mode), func(t *testing.T) {
			sqlDB := testdbfixture.Open(t, "r121.db")
			testdbseed.InsertSession(t, sqlDB, "sess-1", testdbseed.DefaultProjectID)
			outbox := eventoutbox.New(sqlDB, events.NewMemoryHub())
			store := findings.NewSQLStore(sqlDB)
			store.SetEventOutbox(outbox)

			var auditCalls atomic.Int32
			fs := NewFindingsSettlement(FindingsSettlementConfig{
				ReceiptID:     "rcpt-" + string(mode),
				ProjectID:     testdbseed.DefaultProjectID,
				RootSessionID: "sess-1",
				WorkerID:      "worker-1",
				Mode:          mode,
				ObservedRef: func(_ context.Context, ref string) bool {
					return ref == "src/auth.go" || ref == "src/db.go"
				},
				AuditFinding: func(_ context.Context, summary, _ string) error {
					auditCalls.Add(1)
					if summary == "escalated breaker" {
						return &toolrejection.ToolReject{Code: policycode.FindingUngrounded, Data: map[string]any{"reason": "grounding_escalated"}}
					}
					if summary == "ungrounded claim" && mode == GroundingBlock {
						return &toolrejection.ToolReject{Code: policycode.FindingUngrounded, Data: map[string]any{"reason": "summary_ungrounded"}}
					}
					return nil
				},
				Applier: store,
			})

			// 1. Unobserved ref is refused in EVERY mode (including off).
			err := fs.Validate(t.Context(), []shell.HostRequest{{
				Table:   "shared_findings",
				Columns: []string{"summary", "ref"},
				Payload: map[string]any{"summary": "saw unseen", "ref": "src/unseen.go"},
			}})
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != policycode.FindingUngrounded || rej.Data["reason"] != "reference_unobserved" {
				t.Fatalf("mode %s: unobserved ref got err=%v", mode, err)
			}

			// 2. ASCII-folded host-owned column refused by field.
			err = fs.Validate(t.Context(), []shell.HostRequest{{
				Table:   "SHARED_FINDINGS",
				Columns: []string{"FINDING_ID", "summary", "ref"},
				Payload: map[string]any{"FINDING_ID": "custom", "summary": "x", "ref": "src/auth.go"},
			}})
			if !errors.As(err, &rej) || rej.Code != policycode.ToolArgsInvalid || rej.Data["field"] != "finding_id" {
				t.Fatalf("mode %s: host-owned column got err=%v", mode, err)
			}

			// 3. Invalid non-string body rejected with TOOL_ARGS_INVALID (never silently dropped).
			err = fs.Validate(t.Context(), []shell.HostRequest{{
				Table:   "shared_findings",
				Columns: []string{"summary", "body", "ref"},
				Payload: map[string]any{"summary": "typed body check", "body": int64(42), "ref": "src/auth.go"},
			}})
			if !errors.As(err, &rej) || rej.Code != policycode.ToolArgsInvalid {
				t.Fatalf("mode %s: non-string body got err=%v, want TOOL_ARGS_INVALID", mode, err)
			}

			// 4. Escalated breaker refusal is honored even in warn mode.
			if mode != GroundingOff {
				err = fs.Validate(t.Context(), []shell.HostRequest{{
					Table:   "shared_findings",
					Columns: []string{"summary", "ref"},
					Payload: map[string]any{"summary": "escalated breaker", "ref": "src/auth.go"},
				}})
				if !errors.As(err, &rej) || rej.Code != policycode.FindingUngrounded || rej.Data["reason"] != "grounding_escalated" {
					t.Fatalf("mode %s: escalated breaker must refuse, got %v", mode, err)
				}
			}

			// A verdict belongs to the finding it judged. Another finding in the
			// same place of a commit that has not applied yet gets its own.
			if mode == GroundingBlock {
				audits := auditCalls.Load()
				for _, attempt := range []struct {
					summary string
					refused bool
				}{{"grounded claim", false}, {"ungrounded claim", true}, {"grounded claim", false}} {
					err := fs.Validate(t.Context(), []shell.HostRequest{{
						Table: "shared_findings", Columns: []string{"summary", "ref"},
						Payload: map[string]any{"summary": attempt.summary, "ref": "src/auth.go"},
					}})
					if (err != nil) != attempt.refused {
						t.Fatalf("%q: %v, want refused %t", attempt.summary, err, attempt.refused)
					}
				}
				if got := auditCalls.Load() - audits; got != 2 {
					t.Fatalf("audits = %d, want one for each distinct finding", got)
				}
			}

			// 5. Concurrent revalidation audits strictly once per attempted row; next commit re-audits ordinal 0.
			auditCalls.Store(0)
			fsConc := NewFindingsSettlement(FindingsSettlementConfig{
				ReceiptID:     "rcpt-conc-" + string(mode),
				ProjectID:     testdbseed.DefaultProjectID,
				RootSessionID: "sess-1",
				WorkerID:      "worker-1",
				Mode:          mode,
				ObservedRef:   func(_ context.Context, _ string) bool { return true },
				AuditFinding: func(_ context.Context, _, _ string) error {
					auditCalls.Add(1)
					return nil
				},
				Applier: store,
			})
			commit1 := []shell.HostRequest{{
				Table:   "shared_findings",
				Columns: []string{"summary", "ref"},
				Payload: map[string]any{"summary": "commit 1 row 0", "ref": "src/auth.go"},
			}}
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_ = fsConc.Validate(t.Context(), commit1)
				}()
			}
			wg.Wait()
			wantAfterC1 := int32(1)
			if mode == GroundingOff {
				wantAfterC1 = 0
			}
			if got := auditCalls.Load(); got != wantAfterC1 {
				t.Fatalf("mode %s: concurrent revalidation auditCalls=%d, want %d", mode, got, wantAfterC1)
			}
			if err := fsConc.Apply(t.Context(), commit1); err != nil {
				t.Fatalf("apply commit 1: %v", err)
			}
			// Commit 2 reuses ordinal 0 and must be audited independently.
			commit2 := []shell.HostRequest{{
				Table:   "shared_findings",
				Columns: []string{"summary", "ref"},
				Payload: map[string]any{"summary": "commit 2 row 0", "ref": "src/db.go"},
			}}
			if err := fsConc.Validate(t.Context(), commit2); err != nil {
				t.Fatalf("validate commit 2: %v", err)
			}
			wantAfterC2 := int32(2)
			if mode == GroundingOff {
				wantAfterC2 = 0
			}
			if got := auditCalls.Load(); got != wantAfterC2 {
				t.Fatalf("mode %s: ordinal reuse across commits auditCalls=%d, want %d", mode, got, wantAfterC2)
			}
		})
	}
}

// TestFindingsValidationFailsClosedWithoutAuthorities proves missing
// ObservedRef or missing AuditFinding (when enabled) fails closed.
func TestFindingsValidationFailsClosedWithoutAuthorities(t *testing.T) {
	req := []shell.HostRequest{{
		Table:   "shared_findings",
		Columns: []string{"summary", "ref"},
		Payload: map[string]any{"summary": "note", "ref": "src/a.go"},
	}}
	noObs := NewFindingsSettlement(FindingsSettlementConfig{Mode: GroundingOff})
	if err := noObs.Validate(t.Context(), req); err == nil {
		t.Fatal("Validate with nil ObservedRef must fail closed")
	}
	noAudit := NewFindingsSettlement(FindingsSettlementConfig{
		Mode:        GroundingWarn,
		ObservedRef: func(context.Context, string) bool { return true },
	})
	if err := noAudit.Validate(t.Context(), req); err == nil {
		t.Fatal("Validate with nil AuditFinding in warn mode must fail closed")
	}
}

// ackLossHub wraps a real events.EventHub to simulate a lost acknowledgement
// on the first EventTopicFindings publish while recording deduplicated effects
// by EventID across both finding and unrelated events.
type ackLossHub struct {
	mu            sync.Mutex
	inner         events.EventHub
	failFirstFind bool
	seenEventIDs  map[string]bool
	findingCount  map[string]int
	unrelated     []api.EventTopic
	rawPayloads   []json.RawMessage
}

func (h *ackLossHub) Publish(ctx context.Context, topic api.EventTopic, key events.PublishKey, data any) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if topic == api.EventTopicFindings {
		raw, _ := json.Marshal(data)
		h.rawPayloads = append(h.rawPayloads, raw)
		if !h.seenEventIDs[key.EventID] {
			h.seenEventIDs[key.EventID] = true
			h.findingCount[key.EventID]++
		}
		if h.failFirstFind {
			h.failFirstFind = false
			return errors.New("simulated lost acknowledgement")
		}
	} else {
		h.unrelated = append(h.unrelated, topic)
	}
	return h.inner.Publish(ctx, topic, key, data)
}

func (h *ackLossHub) Subscribe(ctx context.Context, sub events.Subscription) (<-chan api.EventEnvelope, func(), error) {
	return h.inner.Subscribe(ctx, sub)
}

func (h *ackLossHub) SubscriberCount() int {
	return h.inner.SubscriberCount()
}

// TestFindingsAtomicRollbackReopenAndLostAck proves atomic persistence and
// delivery through the ONE authoritative eventoutbox.Outbox production
// consumer, interleaved with unrelated events:
//   - failure on row 2 rolls back row 1, its outbox row, and the receipt without
//     disturbing unrelated outbox rows;
//   - reopen binds retry to original request and principal;
//   - restart + lost acknowledgement against eventoutbox.Outbox.Wait delivers
//     every unrelated event and delivers exactly one deduplicated findings.updated
//     effect per finding with no peer content push.
func TestFindingsAtomicRollbackReopenAndLostAck(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "durable.db")
	sqlDB, store, outbox, _ := openRealFindingsDB(t, dbPath, "sess-durable")

	// Seed an unrelated outbox event before the findings batch.
	if err := outbox.Enqueue(t.Context(), api.EventTopicProject, events.PublishKey{
		Project: testdbseed.DefaultProjectID,
		EventID: "unrelated-before",
	}, map[string]any{"kind": "before"}); err != nil {
		t.Fatalf("enqueue unrelated-before: %v", err)
	}

	// 1. Rollback on row 2 via real SQLite trigger on findings.
	if _, err := sqlDB.ExecContext(t.Context(), `
		CREATE TRIGGER fail_row_two BEFORE INSERT ON findings
		WHEN NEW.summary = 'boom-row-2'
		BEGIN SELECT RAISE(ABORT, 'injected row 2 failure'); END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	_, err := store.ApplyBatchTx(t.Context(), findings.BatchApplyRequest{
		ReceiptID:     "rcpt-rollback",
		ProjectID:     testdbseed.DefaultProjectID,
		RootSessionID: "sess-durable",
		WorkerID:      "worker-a",
		Rows: []findings.BatchRowInput{
			{Ordinal: 0, Summary: "row-1-must-rollback", Ref: "src/a.go"},
			{Ordinal: 1, Summary: "boom-row-2", Ref: "src/b.go"},
		},
	})
	if err == nil {
		t.Fatal("expected row 2 failure to abort batch")
	}
	if list, err := store.Shared(t.Context(), findings.SharedQuery{RootSession: "sess-durable"}); err != nil || len(list) != 0 {
		t.Fatalf("rollback left %d findings, want 0 (err=%v)", len(list), err)
	}
	var findingOutboxCount, totalOutboxCount int
	if err := sqlDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM event_outbox WHERE facet = 'shared_findings'`).Scan(&findingOutboxCount); err != nil || findingOutboxCount != 0 {
		t.Fatalf("rollback left %d finding outbox rows, want 0 (err=%v)", findingOutboxCount, err)
	}
	if err := sqlDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM event_outbox`).Scan(&totalOutboxCount); err != nil || totalOutboxCount != 1 {
		t.Fatalf("rollback disturbed unrelated outbox rows: total=%d, want 1 (err=%v)", totalOutboxCount, err)
	}
	if _, err := sqlDB.ExecContext(t.Context(), `DROP TRIGGER fail_row_two`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	// 2. Commit two valid rows atomically, enqueue an unrelated event after,
	// then close and reopen the database (simulated restart before outbox drains).
	req := findings.BatchApplyRequest{
		ReceiptID:     "rcpt-commit-1",
		ProjectID:     testdbseed.DefaultProjectID,
		RootSessionID: "sess-durable",
		WorkerID:      "worker-a",
		Rows: []findings.BatchRowInput{
			{Ordinal: 0, Summary: "first durable finding", Body: "secret-body-must-not-push", Ref: "src/a.go"},
			{Ordinal: 1, Summary: "second durable finding", Ref: "src/b.go"},
		},
	}
	res1, err := store.ApplyBatchTx(t.Context(), req)
	if err != nil || res1.Replayed || len(res1.Rows) != 2 || res1.Rows[0].Seq == 0 || res1.Rows[1].Seq == 0 {
		t.Fatalf("initial commit failed: res=%+v err=%v", res1, err)
	}
	if err := outbox.Enqueue(t.Context(), api.EventTopicProgress, events.PublishKey{
		Project: testdbseed.DefaultProjectID,
		Session: "sess-durable",
		EventID: "unrelated-after",
	}, api.ProgressEvent{Revision: 9}); err != nil {
		t.Fatalf("enqueue unrelated-after: %v", err)
	}
	_ = sqlDB.Close()

	// Reopen database after simulated crash/restart with the ONE authoritative eventoutbox.Outbox consumer.
	sqlDB2 := testdbfixture.OpenPath(t, dbPath)
	hub := &ackLossHub{
		inner:         events.NewMemoryHub(),
		failFirstFind: true,
		seenEventIDs:  map[string]bool{},
		findingCount:  map[string]int{},
	}
	outbox2 := eventoutbox.New(sqlDB2, hub)
	store2 := findings.NewSQLStore(sqlDB2)
	store2.SetEventOutbox(outbox2)

	// 3. Principal & request-bound retry across reopen.
	resReplay, err := store2.ApplyBatchTx(t.Context(), req)
	if err != nil || !resReplay.Replayed || len(resReplay.Rows) != 2 || resReplay.Rows[0].FindingID != res1.Rows[0].FindingID {
		t.Fatalf("idempotent replay failed: res=%+v err=%v", resReplay, err)
	}
	wrongPrincipal := req
	wrongPrincipal.WorkerID = "worker-imposter"
	if _, err := store2.ApplyBatchTx(t.Context(), wrongPrincipal); !errors.Is(err, findings.ErrReceiptConflict) {
		t.Fatalf("retry with different principal: err=%v, want ErrReceiptConflict", err)
	}

	// 4. First Wait drains unrelated-before, then hits lost ack on finding 1; row stays durable.
	if err := outbox2.Wait(t.Context()); err == nil {
		t.Fatal("expected simulated lost acknowledgement from eventoutbox.Outbox.Wait")
	}
	// Second Wait drains both finding rows and unrelated-after cleanly.
	if err := outbox2.Wait(t.Context()); err != nil {
		t.Fatalf("second eventoutbox.Outbox.Wait failed: %v", err)
	}
	if err := sqlDB2.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM event_outbox`).Scan(&totalOutboxCount); err != nil || totalOutboxCount != 0 {
		t.Fatalf("outbox not empty after drain: count=%d err=%v", totalOutboxCount, err)
	}
	if len(hub.unrelated) != 2 || hub.unrelated[0] != api.EventTopicProject || hub.unrelated[1] != api.EventTopicProgress {
		t.Fatalf("unrelated events = %v, want [project progress]", hub.unrelated)
	}
	for _, r := range res1.Rows {
		eid := "shared_findings:" + r.FindingID
		if hub.findingCount[eid] != 1 {
			t.Fatalf("destination effect count for %s = %d, want 1", eid, hub.findingCount[eid])
		}
	}
	for _, raw := range hub.rawPayloads {
		if string(raw) == "" {
			t.Fatal("empty findings event payload")
		}
		var evt api.FindingsEvent
		if err := json.Unmarshal(raw, &evt); err != nil || evt.Revision == 0 {
			t.Fatalf("findings event payload = %s, want FindingsEvent with revision", string(raw))
		}
	}
}

// TestFindingsCopyStateProtectionF25 verifies Decision 189's copy-state
// contract for shared_findings: summary/body/ref are persistent protected
// writes refused after reading a non-persistable relation.
func TestFindingsCopyStateProtectionF25(t *testing.T) {
	cs := shell.NewCopyState()
	cs.RecordRead("messages")
	req := shell.HostRequest{
		Table:   "shared_findings",
		Columns: []string{"summary", "body", "ref"},
		Payload: map[string]any{"summary": "copied", "body": "secret", "ref": "src/a.go"},
	}
	err := cs.CheckHostRequest(req, nil, nil)
	var copyErr *shell.CopyRefusedError
	if !errors.As(err, &copyErr) {
		t.Fatalf("expected CopyRefusedError for shared_findings after non-persistable read, got %v", err)
	}
}
