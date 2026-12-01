package nativegen

import (
	"context"
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/observability"
)

type attemptTiming struct {
	started        time.Time
	acquired       time.Time
	measured       time.Time
	loaded         time.Time
	begun          time.Time
	firstSample    time.Time
	firstVisible   time.Time
	visibleBytes   int
	thoughtOpeners int
	toolCalls      int
}

type attemptSettlement struct {
	memory             *liveLoadError
	outcome            string
	stopReason         string
	truncatedToolState string
}

func terminalOutputOutcome(err error) string {
	if err == nil {
		return "completed"
	}
	if _, ok := failure.AsProviderOutputTruncated(err); ok {
		return "truncated_output"
	}
	if _, ok := failure.AsProviderEmptyCompletion(err); ok {
		return "empty_output"
	}
	return "invalid_output"
}

// log records one summary per correlated native attempt. The last prefill step
// and first sample share a protocol response, so their elapsed time is combined.
func (t attemptTiming) log(ctx context.Context, callID string, cursor *progressCursor, settlement attemptSettlement) {
	if callID == "" {
		return
	}
	done := time.Now()
	fields := []slog.Attr{
		slog.String("call_id", callID),
		slog.String("outcome", settlement.outcome),
		slog.Int("prompt_tokens", cursor.prompt),
		slog.Int("processed_prompt_tokens", cursor.processed),
		slog.Int("reused_prefix_tokens", cursor.reused),
		slog.Int("generated_tokens", cursor.generated),
		slog.Int("visible_text_bytes", t.visibleBytes),
		slog.Int("generated_thought_openers", t.thoughtOpeners),
		slog.Int("released_tool_calls", t.toolCalls),
		slog.Int64("runtime_wait_ms", t.acquired.Sub(t.started).Milliseconds()),
		slog.Int64("prompt_measure_ms", t.measured.Sub(t.acquired).Milliseconds()),
		slog.Int64("ensure_loaded_ms", t.loaded.Sub(t.measured).Milliseconds()),
		slog.Int64("prompt_setup_ms", t.begun.Sub(t.loaded).Milliseconds()),
		slog.Int64("advance_ms", done.Sub(t.begun).Milliseconds()),
	}
	if settlement.truncatedToolState != "" {
		fields = append(fields, slog.String("truncated_tool_state", settlement.truncatedToolState))
	}
	if settlement.stopReason != "" {
		fields = append(fields, slog.String("stop_reason", settlement.stopReason))
	}
	if !t.firstVisible.IsZero() {
		fields = append(fields, slog.Int64("start_to_first_visible_chunk_ms", t.firstVisible.Sub(t.started).Milliseconds()))
	}
	if !t.firstSample.IsZero() {
		fields = append(fields,
			slog.Int64("prefill_to_first_sample_ms", t.firstSample.Sub(t.begun).Milliseconds()),
			slog.Int64("decode_after_first_sample_ms", done.Sub(t.firstSample).Milliseconds()),
		)
	}
	slog.LogAttrs(ctx, slog.LevelInfo, observability.NativeGenerationAttempt, fields...)
}
