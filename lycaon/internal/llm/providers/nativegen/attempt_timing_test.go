package nativegen

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/inference"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestNativeAttemptTiming(t *testing.T) {
	for _, scenario := range []struct {
		name, fault, outcome, stop  string
		limit, processed, generated int
	}{
		{name: "sampled", outcome: "completed", stop: "eos", limit: 2, processed: 3, generated: 2},
		{name: "interrupted before sampling", fault: "before_output", outcome: "interrupted", limit: 2, processed: 1},
		{name: "empty EOS", fault: "empty_eos", outcome: "empty_output", stop: "eos", limit: 2, processed: 3, generated: 1},
		{name: "open channel at EOS", fault: "capped_channel", outcome: "invalid_output", stop: "eos", limit: 2, processed: 3, generated: 2},
		{name: "capped channel", fault: "capped_channel", outcome: "truncated_output", stop: "max_tokens", limit: 1, processed: 3, generated: 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Setenv("PW_NATIVEGEN_REUSED_TOKENS", "1")
			t.Setenv("PW_NATIVEGEN_RESPONSE_FAULT", scenario.fault)
			provider, _ := fixtureProvider(t)
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(old) })
			stream, err := provider.Stream(t.Context(), modelcall.CompletionRequest{
				Debug:     modelcall.RequestDebug{CallID: "timing-test"},
				Messages:  []api.Message{{Role: api.MessageRoleUser, Content: "private fixture prompt"}},
				Tools:     []tools.ToolMeta{{Name: "read"}},
				MaxTokens: scenario.limit,
			})
			testutil.FailErr(t, "open measured native stream", err)
			for range stream {
			}
			var event map[string]any
			testutil.FailErr(t, "decode the single native attempt timing event", json.Unmarshal(logs.Bytes(), &event))
			want := map[string]any{
				"msg": "native generation attempt", "call_id": "timing-test", "outcome": scenario.outcome,
				"prompt_tokens": float64(3), "reused_prefix_tokens": float64(1),
				"processed_prompt_tokens": float64(scenario.processed), "generated_tokens": float64(scenario.generated),
			}
			if scenario.stop != "" {
				want["stop_reason"] = scenario.stop
			}
			for key, value := range want {
				if event[key] != value {
					t.Errorf("%s = %v, want %v", key, event[key], value)
				}
			}
			checkAttemptDurations(t, event, scenario.generated != 0)
			checkAttemptFieldCount(t, event, scenario.generated != 0, scenario.stop != "")
		})
	}
}

func TestNativeAttemptReportsWaitForMemory(t *testing.T) {
	provider, runtime := fixtureProviderBackend(t, "mlx")
	var pressured atomic.Bool
	pressured.Store(true)
	runtime.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{AvailableBytes: 3 << 30, UnderPressure: pressured.Load()}, nil
	}
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	settled := make(chan error, 1)
	go func() {
		stream, err := provider.Stream(t.Context(), modelcall.CompletionRequest{
			Debug:     modelcall.RequestDebug{CallID: "memory-wait-test"},
			Messages:  []api.Message{{Role: api.MessageRoleUser, Content: "Fixture prompt"}},
			MaxTokens: 2,
		})
		if err == nil {
			for chunk := range stream {
				if chunk.Err != nil {
					err = chunk.Err
				}
			}
		}
		settled <- err
	}()
	testutil.WaitFor(t, "foreground sees pressure before logging an attempt", func() bool {
		return runtime.Readiness().State == "insufficient_memory"
	})
	pressured.Store(false)
	select {
	case err := <-settled:
		testutil.FailErr(t, "complete after memory recovers", err)
	case <-t.Context().Done():
		t.Fatal("native attempt did not finish after memory recovered")
	}
	var event map[string]any
	testutil.FailErr(t, "decode native attempt timing", json.Unmarshal(logs.Bytes(), &event))
	if wait, ok := event["runtime_wait_ms"].(float64); !ok || wait < float64(memoryCheckInterval.Milliseconds()) {
		t.Fatalf("runtime wait does not include deferred memory admission: %v", event)
	}
	if event["call_id"] != "memory-wait-test" || event["outcome"] != "completed" {
		t.Fatalf("unexpected attempt event: %v", event)
	}
}

func checkAttemptDurations(t *testing.T, event map[string]any, sampled bool) {
	t.Helper()
	for _, key := range []string{"runtime_wait_ms", "ensure_loaded_ms", "prompt_setup_ms", "advance_ms"} {
		if value, ok := event[key].(float64); !ok || value < 0 {
			t.Errorf("%s = %v, want nonnegative duration", key, event[key])
		}
	}
	first, hasFirst := event["prefill_to_first_sample_ms"].(float64)
	decode, hasDecode := event["decode_after_first_sample_ms"].(float64)
	advance, _ := event["advance_ms"].(float64)
	if hasFirst != sampled || hasDecode != sampled || first < 0 || decode < 0 {
		t.Errorf("invalid sample durations for sampled=%v: %v", sampled, event)
	}
	if residual := advance - first - decode; sampled && (residual < 0 || residual > 1) {
		t.Errorf("unexpected phase accounting for sampled=%v: %v", sampled, event)
	}
}

func checkAttemptFieldCount(t *testing.T, event map[string]any, sampled, hasStopReason bool) {
	t.Helper()
	expectedFields := 13
	if hasStopReason {
		expectedFields++
	}
	if sampled {
		expectedFields += 2
	}
	if len(event) != expectedFields {
		t.Errorf("unexpected fields in metadata-only attempt event: %v", event)
	}
}
