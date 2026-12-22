package coordinationrecords

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func openRealFindingsDB(t *testing.T, dbPath, sessionID string) (*db.Store, *findings.SQLStore) {
	t.Helper()
	sqlDB, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db %s: %v", dbPath, err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if sessionID != "" {
		testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	}
	return sqlDB, findings.NewSQLStore(sqlDB)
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
			store := findings.NewSQLStore(sqlDB)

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
						return &toolrejection.ToolReject{Code: "FINDING_UNGROUNDED", Data: map[string]any{"reason": "grounding_escalated"}}
					}
					if summary == "ungrounded claim" && mode == GroundingBlock {
						return &toolrejection.ToolReject{Code: "FINDING_UNGROUNDED", Data: map[string]any{"reason": "summary_ungrounded"}}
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
			if !errors.As(err, &rej) || rej.Code != "FINDING_UNGROUNDED" || rej.Data["reason"] != "reference_unobserved" {
				t.Fatalf("mode %s: unobserved ref got err=%v", mode, err)
			}

			// 2. ASCII-folded host-owned column refused with COMMAND_DATABASE_HOST_OWNED.
			err = fs.Validate(t.Context(), []shell.HostRequest{{
				Table:   "SHARED_FINDINGS",
				Columns: []string{"FINDING_ID", "summary", "ref"},
				Payload: map[string]any{"FINDING_ID": "custom", "summary": "x", "ref": "src/auth.go"},
			}})
			if !errors.As(err, &rej) || rej.Code != "COMMAND_DATABASE_HOST_OWNED" {
				t.Fatalf("mode %s: host-owned column got err=%v", mode, err)
			}

			// 3. Invalid non-string body rejected with TOOL_ARGS_INVALID (never silently dropped).
			err = fs.Validate(t.Context(), []shell.HostRequest{{
				Table:   "shared_findings",
				Columns: []string{"summary", "body", "ref"},
				Payload: map[string]any{"summary": "typed body check", "body": int64(42), "ref": "src/auth.go"},
			}})
			if !errors.As(err, &rej) || rej.Code != "TOOL_ARGS_INVALID" {
				t.Fatalf("mode %s: non-string body got err=%v, want TOOL_ARGS_INVALID", mode, err)
			}

			// 4. Escalated breaker refusal is honored even in warn mode.
			if mode != GroundingOff {
				err = fs.Validate(t.Context(), []shell.HostRequest{{
					Table:   "shared_findings",
					Columns: []string{"summary", "ref"},
					Payload: map[string]any{"summary": "escalated breaker", "ref": "src/auth.go"},
				}})
				if !errors.As(err, &rej) || rej.Code != "FINDING_UNGROUNDED" || rej.Data["reason"] != "grounding_escalated" {
					t.Fatalf("mode %s: escalated breaker must refuse, got %v", mode, err)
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

// TestFindingsAtomicRollbackReopenAndLostAck proves Decision 259 item 3 on a
// real on-disk SQLite database:
//   - failure on row 2 rolls back row 1, its outbox row, and the receipt;
//   - reopen binds retry to original request and principal (replaying identical
//     requests and rejecting conflicting principal/payload);
//   - restart + lost acknowledgement delivers from durable event_outbox with
//     exactly one effect per finding at each destination.
func TestFindingsAtomicRollbackReopenAndLostAck(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "durable.db")
	sqlDB, store := openRealFindingsDB(t, dbPath, "sess-durable")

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
	if list, err := store.List(t.Context(), "sess-durable", 0); err != nil || len(list) != 0 {
		t.Fatalf("rollback left %d findings, want 0 (err=%v)", len(list), err)
	}
	var outboxCount int
	if err := sqlDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM event_outbox WHERE facet = 'shared_findings'`).Scan(&outboxCount); err != nil || outboxCount != 0 {
		t.Fatalf("rollback left %d outbox rows, want 0 (err=%v)", outboxCount, err)
	}
	if _, err := sqlDB.ExecContext(t.Context(), `DROP TRIGGER fail_row_two`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	// 2. Commit two valid rows atomically, then close and reopen the database (simulated restart).
	req := findings.BatchApplyRequest{
		ReceiptID:     "rcpt-commit-1",
		ProjectID:     testdbseed.DefaultProjectID,
		RootSessionID: "sess-durable",
		WorkerID:      "worker-a",
		Rows: []findings.BatchRowInput{
			{Ordinal: 0, Summary: "first durable finding", Body: "body-1", Ref: "src/a.go"},
			{Ordinal: 1, Summary: "second durable finding", Ref: "src/b.go"},
		},
	}
	res1, err := store.ApplyBatchTx(t.Context(), req)
	if err != nil || res1.Replayed || len(res1.Rows) != 2 || res1.Rows[0].Seq == 0 || res1.Rows[1].Seq == 0 {
		t.Fatalf("initial commit failed: res=%+v err=%v", res1, err)
	}
	_ = sqlDB.Close()

	// Reopen database after simulated crash/restart.
	sqlDB2, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer func() { _ = sqlDB2.Close() }()
	store2 := findings.NewSQLStore(sqlDB2)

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

	// 4. Lost acknowledgement on first drain leaves row in durable outbox; second drain succeeds with 1 effect per finding.
	destEffects := map[string]int{}
	seenAtDest := map[string]bool{}
	lostAckOnce := true
	_, drainErr := store2.DrainFindingOutbox(t.Context(), func(_ context.Context, n findings.OutboxNotification) error {
		if !seenAtDest[n.FindingID] {
			seenAtDest[n.FindingID] = true
			destEffects[n.FindingID]++
		}
		if lostAckOnce {
			lostAckOnce = false
			return errors.New("simulated lost acknowledgement")
		}
		return nil
	})
	if drainErr == nil {
		t.Fatal("expected simulated lost acknowledgement error")
	}
	delivered, err := store2.DrainFindingOutbox(t.Context(), func(_ context.Context, n findings.OutboxNotification) error {
		if !seenAtDest[n.FindingID] {
			seenAtDest[n.FindingID] = true
			destEffects[n.FindingID]++
		}
		return nil
	})
	if err != nil || delivered != 2 {
		t.Fatalf("second drain: delivered=%d err=%v, want 2/nil", delivered, err)
	}
	for _, r := range res1.Rows {
		if destEffects[r.FindingID] != 1 {
			t.Fatalf("destination effect count for %s = %d, want 1", r.FindingID, destEffects[r.FindingID])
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
