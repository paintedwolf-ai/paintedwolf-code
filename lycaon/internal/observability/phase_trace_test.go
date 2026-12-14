package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakePhaseClock struct {
	mu        sync.Mutex
	now       time.Time
	requested []time.Duration
	waiters   []chan time.Time
	signal    chan struct{}
}

func newFakePhaseClock() *fakePhaseClock {
	return &fakePhaseClock{
		now:    time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
		signal: make(chan struct{}, 16),
	}
}

func (c *fakePhaseClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakePhaseClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	ch := make(chan time.Time, 1)
	c.requested = append(c.requested, d)
	c.waiters = append(c.waiters, ch)
	c.mu.Unlock()
	select {
	case c.signal <- struct{}{}:
	default:
	}
	return ch
}

func (c *fakePhaseClock) waitForAfterCount(t *testing.T, want int) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		c.mu.Lock()
		got := len(c.requested)
		c.mu.Unlock()
		if got >= want {
			return
		}
		select {
		case <-c.signal:
		case <-deadline:
			t.Fatalf("timed out waiting for %d After calls (got %d)", want, got)
		}
	}
}

func (c *fakePhaseClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *fakePhaseClock) advanceAndFire(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	waiters := c.waiters
	c.waiters = nil
	c.mu.Unlock()
	for _, ch := range waiters {
		ch <- now
	}
}

func assertNoDuplicateJSONKeys(t *testing.T, line string) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(line))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		t.Fatalf("expected JSON object in %q: %v", line, err)
	}
	seen := map[string]bool{}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			t.Fatalf("read JSON key in %q: %v", line, err)
		}
		key, ok := keyTok.(string)
		if !ok {
			t.Fatalf("expected string key, got %T", keyTok)
		}
		if seen[key] {
			t.Fatalf("duplicate JSON key %q in record: %s", key, line)
		}
		seen[key] = true
		var discard any
		if err := dec.Decode(&discard); err != nil {
			t.Fatalf("decode value for %q in %q: %v", key, line, err)
		}
	}
}

func decodeJSONLogLines(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		assertNoDuplicateJSONKeys(t, line)
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode log line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	return records
}

func TestPhaseTraceHeartbeatCancellationAndIndependentUtilityIdentity(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(NewRedactingHandler(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	t.Cleanup(func() { slog.SetDefault(prev) })

	clock := newFakePhaseClock()
	phaseClockMu.Lock()
	prevClock := activePhaseClock
	activePhaseClock = PhaseClock{Now: clock.Now, After: clock.After}
	phaseClockMu.Unlock()
	t.Cleanup(func() {
		phaseClockMu.Lock()
		activePhaseClock = prevClock
		phaseClockMu.Unlock()
	})
	coordCtx := WithCallIdentity(t.Context(), CallIdentity{
		SessionID: "1234567890abcdef",
		TurnID:    "turn-1",
		AttemptID: "attempt-1",
		CallID:    "call-coord-1",
		Role:      CallRoleCoordinator,
		Purpose:   "model_turn",
	})

	// Separate utility call must have its own CallID and no parent span from coordinator.
	utilCtx, utilID := WithIndependentCall(coordCtx, CallRoleUtility, "session_title", "1234567890abcdef")
	if utilID.CallID == "" || utilID.CallID == "call-coord-1" {
		t.Fatalf("utility CallID = %q, want distinct non-empty ID", utilID.CallID)
	}
	if utilID.ParentSpanID != "" {
		t.Fatalf("utility ParentSpanID = %q, want empty for independent call", utilID.ParentSpanID)
	}
	_, utilSpan := BeginBlockingPhase(utilCtx, "utility_call", nil)
	utilSpan.End(nil)

	// Coordinator blocking phase emits entered, 5s heartbeat, 30s heartbeat, and canceled terminal record.
	// Also verifies duplicate key collapse (owner_job_seq updated from 1 to 2) and full redaction of sensitive counts.
	var heartbeatCount int
	_, span := BeginBlockingPhase(coordCtx, "credential_wait", func() []any {
		heartbeatCount++
		return []any{
			"owner_job_seq", heartbeatCount + 1,
			"directories", 42,
			"credential_candidates", 3,
			"credential_bytes", 128,
			"credential_files_read", 3,
		}
	}, "wait_mode", "waiter", "owner_job_seq", 1)

	clock.waitForAfterCount(t, 1)
	clock.advanceAndFire(PhaseWaitFirstHeartbeat)
	clock.waitForAfterCount(t, 2)
	clock.advanceAndFire(PhaseWaitRepeatHeartbeat)
	clock.waitForAfterCount(t, 3)

	clock.advance(2 * time.Second)
	span.End(context.Canceled, "credential_candidates", 3)

	clock.mu.Lock()
	intervals := append([]time.Duration(nil), clock.requested...)
	clock.mu.Unlock()
	if len(intervals) < 3 || intervals[0] != PhaseWaitFirstHeartbeat || intervals[1] != PhaseWaitRepeatHeartbeat || intervals[2] != PhaseWaitRepeatHeartbeat {
		t.Fatalf("heartbeat intervals = %v, want [5s 30s 30s ...]", intervals)
	}

	records := decodeJSONLogLines(t, buf.String())
	var entered, waiting, canceled int
	for _, rec := range records {
		if rec["msg"] != "host phase" || rec["phase"] != "credential_wait" {
			continue
		}
		if rec["call_id"] != "call-coord-1" || rec["turn_id"] != "turn-1" || rec["attempt_id"] != "attempt-1" || rec["role"] != string(CallRoleCoordinator) {
			t.Fatalf("unexpected identity attrs on record: %v", rec)
		}
		if rec["session_id"] != ShortSessionID("1234567890abcdef") {
			t.Fatalf("session_id = %v, want %q", rec["session_id"], ShortSessionID("1234567890abcdef"))
		}
		switch rec["state"] {
		case string(PhaseStateEntered):
			entered++
		case string(PhaseStateWaiting):
			waiting++
			if rec["credential_files_read"] != "[REDACTED]" || rec["credential_candidates"] != "[REDACTED]" || rec["credential_bytes"] != "[REDACTED]" {
				t.Fatalf("sensitive credential counts were not redacted: %v", rec)
			}
			if rec["directories"] != float64(42) {
				t.Fatalf("unexpected directories count: %v", rec)
			}
		case string(PhaseStateCanceled):
			canceled++
			if rec["result"] != string(PhaseResultCanceled) {
				t.Fatalf("canceled record result = %v, want canceled", rec["result"])
			}
			if rec["credential_candidates"] != "[REDACTED]" {
				t.Fatalf("terminal credential_candidates = %v, want [REDACTED]", rec["credential_candidates"])
			}
			if rec["duration_ms"] != float64(37000) {
				t.Fatalf("canceled duration_ms = %v, want 37000", rec["duration_ms"])
			}
		}
	}
	if entered != 1 || waiting != 2 || canceled != 1 {
		t.Fatalf("counts entered=%d waiting=%d canceled=%d, want 1, 2, 1", entered, waiting, canceled)
	}
}
