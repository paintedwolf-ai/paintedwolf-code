package nativegen

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestStreamCappedToolCannotFinishAsSuccess(t *testing.T) {
	t.Setenv("PW_NATIVEGEN_RESPONSE_FAULT", "capped_tool")
	provider, _ := fixtureProvider(t)
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Fixture"}}, Tools: []tools.ToolMeta{{Name: "read"}}, MaxTokens: 1}
	completion, err := provider.Complete(t.Context(), req)
	var truncated *failure.ProviderOutputTruncatedError
	if !errors.As(err, &truncated) || truncated.CompletionTokens != 1 || !truncated.ToolCallTruncated || truncated.NoAutomaticRetry || !truncated.NoCallsReleased || truncated.ToolName != "" {
		t.Fatalf("cap = %+v, %v", completion, err)
	}
	if completion != nil && len(completion.ToolCalls) != 0 {
		t.Fatal("capped header produced calls")
	}
}

func TestCappedToolArgumentExposesOnlyRegisteredNameAndSize(t *testing.T) {
	t.Setenv("PW_NATIVEGEN_RESPONSE_FAULT", "capped_quoted_arg")
	provider, _ := fixtureProvider(t)
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Fixture"}}, Tools: []tools.ToolMeta{{Name: "read"}}, MaxTokens: 4}
	completion, err := provider.Complete(t.Context(), req)
	var truncated *failure.ProviderOutputTruncatedError
	if !errors.As(err, &truncated) || truncated.NoAutomaticRetry || !truncated.NoCallsReleased || !truncated.ToolCallTruncated || truncated.ToolName != "read" || truncated.ToolArgsBytes != len(`{path:<|"|>private argument`) || strings.Contains(err.Error(), "private argument") {
		t.Fatalf("tool cap = %+v, %v", truncated, err)
	}
	if completion != nil && len(completion.ToolCalls) != 0 {
		t.Fatal("unfinished tool became executable")
	}
}

func TestNativeArgumentProgressContainsOnlyItsSampleCount(t *testing.T) {
	t.Setenv("PW_NATIVEGEN_RESPONSE_FAULT", "capped_quoted_arg")
	provider, runtime := fixtureProvider(t)
	runtime.config.ContextLimit = 4096
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Fixture"}}, Tools: []tools.ToolMeta{{Name: "read"}}, MaxTokens: 1025}
	stream, err := provider.Stream(t.Context(), req)
	testutil.FailErr(t, "start stream", err)
	last := 0
	for chunk := range stream {
		if chunk.Content != "" || chunk.Reasoning != "" || len(chunk.ToolCalls) != 0 {
			t.Fatal("private tool argument reached the stream")
		}
		if chunk.Done {
			var truncated *failure.ProviderOutputTruncatedError
			if !errors.As(chunk.Err, &truncated) || !truncated.NoCallsReleased || chunk.ComposingTokens != 0 {
				t.Fatalf("terminal state = %+v", chunk)
			}
			continue
		}
		if chunk.ComposingTokens > 0 {
			if chunk.ComposingTokens != last+1 {
				t.Fatalf("count advanced from %d to %d", last, chunk.ComposingTokens)
			}
			last = chunk.ComposingTokens
		}
	}
	if last != req.MaxTokens-1 {
		t.Fatalf("last live count = %d", last)
	}
}

func TestThinkingOffRejectsFirstGeneratedThoughtOpener(t *testing.T) {
	t.Setenv("PW_NATIVEGEN_RESPONSE_FAULT", "capped_channel")
	provider, _ := fixtureProvider(t)
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Fixture"}}, MaxTokens: 2}
	completion, err := provider.Complete(t.Context(), req)
	var diagnostic *OutputProtocolError
	if !errors.As(err, &diagnostic) || diagnostic.Reason != "thinking_disabled" || completion.Usage.CompletionTokens != 1 {
		t.Fatalf("unexpected thought opener: %+v, %v", completion, err)
	}
}

func TestStreamRejectsOrphanControlWithTypedProtocolFacts(t *testing.T) {
	t.Setenv("PW_NATIVEGEN_RESPONSE_FAULT", "orphan_channel")
	provider, _ := fixtureProvider(t)
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Fixture"}}, Tools: []tools.ToolMeta{{Name: "read"}}, MaxTokens: 2}
	completion, err := provider.Complete(t.Context(), req)
	var protocol *failure.ProviderOutputProtocolError
	var diagnostic *OutputProtocolError
	if !errors.As(err, &protocol) || !errors.As(err, &diagnostic) || protocol.Kind != failure.MalformedEnvelope || protocol.ProviderID != "fixture" || protocol.Model != DefaultModelID || diagnostic.Controls[0].ID != 101 {
		t.Fatalf("failure = %+v, %v", protocol, err)
	}
	if completion != nil && len(completion.ToolCalls) != 0 {
		t.Fatal("rejected output produced calls")
	}
}

func TestStreamRefusesOldNativeProtocolBeforeBegin(t *testing.T) {
	t.Setenv("PW_NATIVEGEN_OLD_PROTOCOL", "1")
	provider, runtime := fixtureProvider(t)
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Fixture"}}, MaxTokens: 2}
	if _, err := provider.Stream(t.Context(), req); err == nil {
		t.Fatal("accepted previous protocol version")
	}
	if runtime.loaded != nil || runtime.config.HostMemory.Snapshot().ReservedBytes != 0 {
		t.Fatal("old protocol retained model")
	}
}

func TestRejectedOrCappedEnvelopeDiscardsBufferedCalls(t *testing.T) {
	for fault, capped := range map[string]bool{"buffered_then_orphan": false, "buffered_then_cap": true, "closed_then_channel_cap": true} {
		t.Run(fault, func(t *testing.T) {
			t.Setenv("PW_NATIVEGEN_RESPONSE_FAULT", fault)
			provider, _ := fixtureProvider(t)
			req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Fixture"}}, Tools: []tools.ToolMeta{{Name: "read"}}, MaxTokens: 4}
			stream, err := provider.Stream(t.Context(), req)
			if err != nil {
				t.Fatalf("start stream: %v", err)
			}
			terminal := false
			for chunk := range stream {
				if len(chunk.ToolCalls) != 0 {
					t.Fatal("failed envelope released buffered calls")
				}
				if chunk.Done {
					terminal = chunk.Err != nil
					var truncated *failure.ProviderOutputTruncatedError
					if errors.As(chunk.Err, &truncated) != capped || capped && !truncated.NoCallsReleased {
						t.Fatalf("terminal error = %+v, want a cap that withheld its calls: %v", chunk.Err, capped)
					}
				}
			}
			if !terminal {
				t.Fatal("missing terminal failure")
			}
		})
	}
}

func TestNativeVisibleTokenLimitCarriesPartialTextAndStopReason(t *testing.T) {
	provider, _ := fixtureProvider(t)
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Fixture"}}, MaxTokens: 1}
	completion, err := provider.Complete(t.Context(), req)
	var truncated *failure.ProviderOutputTruncatedError
	if !errors.As(err, &truncated) || truncated.FinishReason != "max_tokens" || completion.FinishReason != truncated.FinishReason || completion.Content != "4" {
		t.Fatalf("capped reply = %+v, %v", completion, err)
	}
	req.MaxTokens = 2
	completion, err = provider.Complete(t.Context(), req)
	if err != nil || completion.FinishReason != "eos" || completion.Content != "4" {
		t.Fatalf("complete reply = %+v, %v", completion, err)
	}
}

func TestLongRepeatedSourceReachesNaturalEOS(t *testing.T) {
	t.Setenv("PW_NATIVEGEN_RESPONSE_FAULT", "long_source")
	provider, runtime := fixtureProvider(t)
	runtime.config.ContextLimit = 16384
	req := modelcall.CompletionRequest{
		Messages:  []api.Message{{Role: api.MessageRoleUser, Content: "Expand the counter program."}},
		MaxTokens: 8192,
	}
	completion, err := provider.Complete(t.Context(), req)
	testutil.FailErr(t, "complete long native source", err)
	if completion.Content != strings.Repeat("count += 1\n", 1000) ||
		completion.FinishReason != "eos" || completion.Usage.CompletionTokens != 5001 {
		t.Fatalf("got %d bytes, %s, %d tokens", len(completion.Content), completion.FinishReason, completion.Usage.CompletionTokens)
	}
}
