package coordinationrecords

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

type memoryFindingsStore struct {
	mu    sync.Mutex
	next  int64
	items map[string][]findings.Finding
}

func newMemoryFindingsStore() *memoryFindingsStore {
	return &memoryFindingsStore{items: map[string][]findings.Finding{}}
}

func (m *memoryFindingsStore) Append(_ context.Context, sessionID, agent, summary, ref, body string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, f := range m.items[sessionID] {
		if f.Agent == agent && f.Summary == summary && f.Ref == ref {
			return false, nil
		}
	}
	m.next++
	m.items[sessionID] = append(m.items[sessionID], findings.Finding{
		ID:      m.next,
		Agent:   agent,
		Summary: summary,
		Ref:     ref,
		Body:    body,
		HasBody: body != "",
		TS:      time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC),
	})
	return true, nil
}

func (m *memoryFindingsStore) Delivery(_ context.Context, _ string) (findings.Delivery, error) {
	return findings.Delivery{}, nil
}
func (m *memoryFindingsStore) CommitDelivery(_ context.Context, _, _ string, _ findings.Delivery) error {
	return nil
}
func (m *memoryFindingsStore) Get(_ context.Context, sessionID string, id int64) (findings.Finding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, f := range m.items[sessionID] {
		if f.ID == id {
			return f, nil
		}
	}
	return findings.Finding{}, findings.ErrNotFound
}
func (m *memoryFindingsStore) Recent(_ context.Context, sessionID, _ string, after int64, limit int, _ time.Time) ([]findings.Finding, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []findings.Finding
	var next int64 = after
	for _, f := range m.items[sessionID] {
		if f.ID <= after {
			continue
		}
		out = append(out, f)
		next = f.ID
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, next, nil
}
func (m *memoryFindingsStore) List(_ context.Context, sessionID string, _ int) ([]findings.Finding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]findings.Finding, len(m.items[sessionID]))
	copy(cp, m.items[sessionID])
	return cp, nil
}

// TestFindingsContractR121AcrossModes exercises R121 in off, warn, and block
// modes: observed-ref enforcement in off, single warning per (receipt, ordinal),
// duplicate unchanged, host-owned refusal, and crash-after-commit outbox recovery.
func TestFindingsContractR121AcrossModes(t *testing.T) {
	for _, mode := range []GroundingMode{GroundingOff, GroundingWarn, GroundingBlock} {
		t.Run("mode="+string(mode), func(t *testing.T) {
			store := newMemoryFindingsStore()
			outbox := NewMemoryFindingOutbox()
			delivered := map[string]int{}
			auditCalls := 0

			fs := NewFindingsSettlement(FindingsSettlementConfig{
				ReceiptID:     "rcpt-1",
				RootSessionID: "sess-1",
				WorkerID:      "worker-1",
				Mode:          mode,
				ObservedRef: func(_ context.Context, ref string) bool {
					return ref == "src/auth.go" || ref == "src/db.go"
				},
				AuditFinding: func(_ context.Context, summary, _ string) error {
					auditCalls++
					if summary == "ungrounded claim" {
						return &toolrejection.ToolReject{Code: "FINDING_UNGROUNDED", Data: map[string]any{"reason": "summary_ungrounded"}}
					}
					return nil
				},
				Store:  store,
				Outbox: outbox,
				Deliver: func(_ context.Context, entry FindingOutboxEntry) error {
					delivered[entry.FindingID]++
					return nil
				},
				SkipPostCommit: true, // simulate crash after commit before delivery
			})

			// 1. Unobserved ref is refused in EVERY mode (including off!).
			unobs := []shell.HostRequest{{
				Table:   "shared_findings",
				Columns: []string{"summary", "ref"},
				Payload: map[string]any{"summary": "saw unseen file", "ref": "src/unseen.go"},
			}}
			err := fs.Validate(t.Context(), unobs)
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != "FINDING_UNGROUNDED" || rej.Data["reason"] != "reference_unobserved" {
				t.Fatalf("mode %s: unobserved ref got err=%v, want FINDING_UNGROUNDED/reference_unobserved", mode, err)
			}

			// 2. Host-owned column is refused with COMMAND_DATABASE_HOST_OWNED.
			hostOwned := []shell.HostRequest{{
				Table:   "shared_findings",
				Columns: []string{"finding_id", "summary", "ref"},
				Payload: map[string]any{"finding_id": "custom", "summary": "x", "ref": "src/auth.go"},
			}}
			err = fs.Validate(t.Context(), hostOwned)
			if !errors.As(err, &rej) || rej.Code != "COMMAND_DATABASE_HOST_OWNED" {
				t.Fatalf("mode %s: host-owned column got err=%v, want COMMAND_DATABASE_HOST_OWNED", mode, err)
			}

			// 3. Two valid rows in one commit: crash after commit, then DeliverPending delivers each once.
			twoRows := []shell.HostRequest{
				{Table: "shared_findings", Columns: []string{"summary", "body", "ref"}, Payload: map[string]any{"summary": "auth uses hmac", "body": "detail 1", "ref": "src/auth.go"}},
				{Table: "shared_findings", Columns: []string{"summary", "ref"}, Payload: map[string]any{"summary": "db uses wal", "ref": "src/db.go"}},
			}
			if err := fs.Validate(t.Context(), twoRows); err != nil {
				t.Fatalf("mode %s: validate two rows: %v", mode, err)
			}
			if err := fs.Apply(t.Context(), twoRows); err != nil {
				t.Fatalf("mode %s: apply two rows: %v", mode, err)
			}
			if len(delivered) != 0 {
				t.Fatalf("expected 0 deliveries before recovery, got %d", len(delivered))
			}
			if err := fs.DeliverPending(t.Context()); err != nil {
				t.Fatalf("deliver pending: %v", err)
			}
			if len(delivered) != 2 {
				t.Fatalf("expected 2 delivered findings after recovery, got %d", len(delivered))
			}
			// Re-running delivery delivers nothing more (deduplicated by finding_id).
			if err := fs.DeliverPending(t.Context()); err != nil {
				t.Fatalf("second deliver pending: %v", err)
			}
			for id, n := range delivered {
				if n != 1 {
					t.Fatalf("finding %s delivered %d times, want 1", id, n)
				}
			}

			// 4. Duplicate row reports unchanged and notifies no one.
			dupRow := []shell.HostRequest{{
				Table:   "shared_findings",
				Columns: []string{"summary", "ref"},
				Payload: map[string]any{"summary": "auth uses hmac", "ref": "src/auth.go"},
			}}
			if err := fs.Apply(t.Context(), dupRow); err != nil {
				t.Fatalf("apply duplicate: %v", err)
			}
			last := fs.Statuses[len(fs.Statuses)-1]
			if last.Status != "unchanged" {
				t.Fatalf("duplicate status=%q, want unchanged", last.Status)
			}

			// 5. Ungrounded summary: warn audits once across repeated validation; block refuses.
			auditCalls = 0
			fs2 := NewFindingsSettlement(FindingsSettlementConfig{
				ReceiptID:     "rcpt-warn",
				RootSessionID: "sess-1",
				WorkerID:      "worker-1",
				Mode:          mode,
				ObservedRef:   func(_ context.Context, _ string) bool { return true },
				AuditFinding: func(_ context.Context, _, _ string) error {
					auditCalls++
					return &toolrejection.ToolReject{Code: "FINDING_UNGROUNDED", Data: map[string]any{"reason": "summary_ungrounded"}}
				},
				Store:  store,
				Outbox: outbox,
			})
			ungrounded := []shell.HostRequest{{
				Table:   "shared_findings",
				Columns: []string{"summary", "ref"},
				Payload: map[string]any{"summary": "ungrounded claim", "ref": "src/auth.go"},
			}}
			err1 := fs2.Validate(t.Context(), ungrounded)
			err2 := fs2.Validate(t.Context(), ungrounded)
			switch mode {
			case GroundingOff:
				if err1 != nil || auditCalls != 0 {
					t.Fatalf("off mode: err=%v auditCalls=%d, want nil/0", err1, auditCalls)
				}
			case GroundingWarn:
				if err1 != nil || err2 != nil || auditCalls != 1 {
					t.Fatalf("warn mode: err1=%v err2=%v auditCalls=%d, want nil/nil/1", err1, err2, auditCalls)
				}
			case GroundingBlock:
				if err1 == nil || err2 == nil || auditCalls != 1 {
					t.Fatalf("block mode: err1=%v err2=%v auditCalls=%d, want err/err/1", err1, err2, auditCalls)
				}
			}
		})
	}
}

// TestFindingsCopyStateProtectionF25 verifies Decision 189's copy-state
// contract for shared_findings: summary/body/ref are persistent protected
// writes that are refused after reading a non-persistable relation.
func TestFindingsCopyStateProtectionF25(t *testing.T) {
	cs := shell.NewCopyState()
	cs.RecordRead("messages") // non-persistable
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
