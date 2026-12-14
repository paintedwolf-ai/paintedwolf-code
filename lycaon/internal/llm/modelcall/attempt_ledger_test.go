package modelcall

import (
	"net/http"
	"strings"
	"testing"
)

func TestBindPhysicalAttemptUsageRequiresExactAttemptMatch(t *testing.T) {
	cap := &RequestControlCapture{}
	for range MaxTrackedPhysicalAttempts + 2 {
		cap.RecordPhysicalAttempt(PhysicalAttemptObservation{
			Dialect:    WireDialectAnthropic,
			StatusCode: http.StatusServiceUnavailable,
			Outcome:    AttemptOutcomeFailed,
		}, []byte(`{"messages":[]}`))
	}
	if cap.PhysicalAttemptCount() != MaxTrackedPhysicalAttempts+2 {
		t.Fatalf("physical count = %d, want %d", cap.PhysicalAttemptCount(), MaxTrackedPhysicalAttempts+2)
	}
	if got := cap.OverflowSummary().OverflowAttempts; got != 2 {
		t.Fatalf("overflow attempts = %d, want 2", got)
	}

	// Binding overflowed attempt 33 MUST NOT mutate retained attempt 32.
	usage33 := &TokenUsage{Present: true, PromptTokens: 1200, CacheReadInputTokens: 800}
	if ok := cap.BindPhysicalAttemptUsage(MaxTrackedPhysicalAttempts+1, AttemptOutcomeSucceeded, usage33); ok {
		t.Fatal("binding overflowed attempt 33 should return false")
	}
	// Binding unknown positive ID or non-positive ID MUST NOT mutate any entry.
	if ok := cap.BindPhysicalAttemptUsage(999, AttemptOutcomeSucceeded, &TokenUsage{Present: true, PromptTokens: 500}); ok {
		t.Fatal("binding unknown attempt 999 should return false")
	}
	if ok := cap.BindPhysicalAttemptUsage(0, AttemptOutcomeSucceeded, &TokenUsage{Present: true, PromptTokens: 300}); ok {
		t.Fatal("binding attempt 0 should return false")
	}

	retained := cap.PhysicalAttempts()
	last := retained[len(retained)-1]
	if last.AttemptSeq != MaxTrackedPhysicalAttempts {
		t.Fatalf("last retained attempt seq = %d, want %d", last.AttemptSeq, MaxTrackedPhysicalAttempts)
	}
	if last.Outcome != AttemptOutcomeFailed || last.Usage != nil {
		t.Fatalf("attempt 32 was mutated by unbound outcome: %+v", last)
	}
	overflow := cap.OverflowSummary()
	if overflow.UnboundOutcomes != 3 || overflow.UnboundUsage.PromptTokens != 2000 {
		t.Fatalf("overflow summary lost unbound accounting: %+v", overflow)
	}

	// Out-of-order exact match on attempt 2 updates ONLY attempt 2.
	usage2 := &TokenUsage{Present: true, PromptTokens: 400, CacheCreationInputTokens: 400}
	if ok := cap.BindPhysicalAttemptUsage(2, AttemptOutcomeSucceeded, usage2); !ok {
		t.Fatal("exact bind for attempt 2 failed")
	}
	retained = cap.PhysicalAttempts()
	if retained[1].Usage == nil || retained[1].Usage.PromptTokens != 400 || retained[1].Outcome != AttemptOutcomeSucceeded {
		t.Fatalf("attempt 2 not updated: %+v", retained[1])
	}
	if retained[0].Usage != nil || retained[2].Usage != nil {
		t.Fatal("exact bind mutated neighbor attempts")
	}
}

func TestSanitizeHeadersAndEndpointAllowlistOnly(t *testing.T) {
	h := http.Header{}
	h.Set("Authorization", "Bearer super-secret-token")
	h.Set("x-api-key", "sk-ant-secret")
	h.Set("X-Amz-Security-Token", "aws-session-secret")
	h.Set("X-Client-Key", "custom-secret-client-key")
	h.Set("X-Private-Context", "private-user-context")
	h.Set("Anthropic-Version", "2023-06-01")
	h.Set("Anthropic-Beta", strings.Repeat("b", 300))
	h.Set("X-Session-Affinity", "tenant-secret-session-id")

	sanitized := SanitizeHeaders(h)
	for _, forbidden := range []string{
		"Authorization", "X-Api-Key", "X-Amz-Security-Token",
		"X-Client-Key", "X-Private-Context",
	} {
		if _, exists := sanitized[forbidden]; exists {
			t.Fatalf("forbidden header %q survived sanitization", forbidden)
		}
	}
	if sanitized["Anthropic-Version"] != "2023-06-01" {
		t.Fatalf("allowed version header missing: %+v", sanitized)
	}
	if len(sanitized["Anthropic-Beta"]) != maxSanitizedHeaderLen {
		t.Fatalf("oversized allowlisted header not capped: len=%d", len(sanitized["Anthropic-Beta"]))
	}
	if aff := sanitized["X-Session-Affinity"]; !strings.HasPrefix(aff, "sha256:") || strings.Contains(aff, "tenant-secret") {
		t.Fatalf("affinity header leaked raw value: %q", aff)
	}

	rawURL := "https://user:pass@proxy.internal.example:8443/private/tenant/v1/messages?api_key=secret123#frag"
	ep := SanitizeEndpoint(rawURL)
	for _, leaked := range []string{"user", "pass", "api_key", "secret123", "private", "tenant", "frag"} {
		if strings.Contains(ep, leaked) {
			t.Fatalf("sanitized endpoint %q leaked %q", ep, leaked)
		}
	}
	if !strings.HasPrefix(ep, "https://proxy.internal.example:8443/#") {
		t.Fatalf("unexpected sanitized endpoint: %q", ep)
	}
}

func TestSerializationVsPhysicalAttemptDistinction(t *testing.T) {
	t.Run("one serialization with two physical attempts", func(t *testing.T) {
		cap := &RequestControlCapture{}
		cap.RecordDispatchWithDialect(CompletionRequest{Model: "m"}, WireDialectAnthropic, []byte(`{"messages":[]}`))
		cap.RecordPhysicalAttempt(PhysicalAttemptObservation{StatusCode: 503, Outcome: AttemptOutcomeFailed}, []byte(`{"messages":[]}`))
		cap.RecordPhysicalAttempt(PhysicalAttemptObservation{StatusCode: 200, Outcome: AttemptOutcomeSucceeded}, []byte(`{"messages":[]}`))
		if cap.SerializationCount() != 1 || cap.PhysicalAttemptCount() != 2 {
			t.Fatalf("counts = (%d, %d), want (1, 2)", cap.SerializationCount(), cap.PhysicalAttemptCount())
		}
	})

	t.Run("outer reserialization produces two serializations and two physical attempts", func(t *testing.T) {
		cap := &RequestControlCapture{}
		for range 2 {
			cap.RecordDispatchWithDialect(CompletionRequest{Model: "m"}, WireDialectOpenAICompat, []byte(`{"messages":[]}`))
			cap.RecordPhysicalAttempt(PhysicalAttemptObservation{StatusCode: 200, Outcome: AttemptOutcomeSucceeded}, []byte(`{"messages":[]}`))
		}
		if cap.SerializationCount() != 2 || cap.PhysicalAttemptCount() != 2 {
			t.Fatalf("counts = (%d, %d), want (2, 2)", cap.SerializationCount(), cap.PhysicalAttemptCount())
		}
	})

	t.Run("refused attempt before send has one serialization and zero physical attempts", func(t *testing.T) {
		cap := &RequestControlCapture{}
		cap.RecordDispatchWithDialect(CompletionRequest{Model: "m"}, WireDialectAnthropic, []byte(`{"messages":[]}`))
		if cap.SerializationCount() != 1 || cap.PhysicalAttemptCount() != 0 {
			t.Fatalf("counts = (%d, %d), want (1, 0)", cap.SerializationCount(), cap.PhysicalAttemptCount())
		}
	})
}
