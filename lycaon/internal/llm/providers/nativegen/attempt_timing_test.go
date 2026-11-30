package nativegen

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/observability"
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
		{name: "unexpected channel opener", fault: "capped_channel", outcome: "invalid_output", limit: 2, processed: 3, generated: 1},
		{name: "capped channel", fault: "capped_channel", outcome: "invalid_output", stop: "max_tokens", limit: 1, processed: 3, generated: 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Setenv("PW_NATIVEGEN_REUSED_TOKENS", "1")
			t.Setenv("PW_NATIVEGEN_RESPONSE_FAULT", scenario.fault)
			provider, _ := fixtureProvider(t)
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(observability.NewRedactingHandler(slog.NewJSONHandler(&logs, nil))))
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
			visible := scenario.name == "sampled"
			var visibleBytes, openers float64
			if visible {
				visibleBytes = 1
			}
			if scenario.fault == "capped_channel" {
				openers = 1
			}
			if event["visible_text_bytes"] != visibleBytes || event["generated_thought_openers"] != openers || event["released_tool_calls"] != float64(0) {
				t.Fatalf("invalid output counts: %v", event)
			}
			firstVisible, recorded := event["start_to_first_visible_chunk_ms"].(float64)
			if recorded != visible || firstVisible < 0 {
				t.Fatalf("invalid first visible chunk time: %v", event)
			}
			checkAttemptFieldCount(t, event, scenario.generated != 0, scenario.stop != "", visible)
		})
	}
}

func checkAttemptDurations(t *testing.T, event map[string]any, sampled bool) {
	t.Helper()
	for _, key := range []string{"runtime_wait_ms", "prompt_measure_ms", "ensure_loaded_ms", "prompt_setup_ms", "advance_ms"} {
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

func checkAttemptFieldCount(t *testing.T, event map[string]any, sampled, hasStopReason, visible bool) {
	t.Helper()
	expectedFields := 17
	if visible {
		expectedFields++
	}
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
