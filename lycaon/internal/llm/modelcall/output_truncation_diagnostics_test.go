package modelcall_test

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOutputTruncationDiagnosticsAbsentAndPresent(t *testing.T) {
	t.Parallel()

	rawSecret := `{"path":"secret.txt","content":"DO_NOT_EMIT_RAW_ARGUMENT_VALUE`
	call := api.ToolCall{
		ID:            "call_diag_1",
		Name:          "write",
		ArgsTruncated: true,
	}

	// Absent diagnostics: records cut tool call with zero raw byte count.
	absentErr := modelcall.NewOutputTruncatedError(
		"openai", "gpt-4o", "length", modelcall.TokenUsage{}, 1024, modelinfo.Entry{},
		[]api.ToolCall{call}, nil,
	)
	if !absentErr.ToolCallTruncated || absentErr.ToolName != "write" || absentErr.ToolArgsBytes != 0 {
		t.Fatalf("absent diagnostics: got truncated=%v name=%q bytes=%d, want true/write/0",
			absentErr.ToolCallTruncated, absentErr.ToolName, absentErr.ToolArgsBytes)
	}

	absentSummary := observability.SummarizeLLMCompletionForTools("", []api.ToolCall{call}, nil, nil)
	if len(absentSummary.ToolCalls) != 1 {
		t.Fatalf("absent summary tool calls = %d, want 1", len(absentSummary.ToolCalls))
	}
	if absentSummary.ToolCalls[0].RawArgsBytes != nil {
		t.Fatalf("absent summary RawArgsBytes = %v, want nil", *absentSummary.ToolCalls[0].RawArgsBytes)
	}
	if absentSummary.ToolCalls[0].ArgsParseOutcome != "truncated" {
		t.Fatalf("absent summary ArgsParseOutcome = %q, want truncated", absentSummary.ToolCalls[0].ArgsParseOutcome)
	}

	// Present diagnostics: populates raw byte count without emitting raw argument text.
	diags := map[string]toolcontract.ToolCallArgsDiagnostic{
		call.ID: {
			RawBytes:     len(rawSecret),
			ParseOutcome: "truncated",
			RawDigest:    providerwire.RawArgumentsDigest(rawSecret),
		},
	}
	presentErr := modelcall.NewOutputTruncatedError(
		"openai", "gpt-4o", "length", modelcall.TokenUsage{}, 1024, modelinfo.Entry{},
		[]api.ToolCall{call}, diags,
	)
	if !presentErr.ToolCallTruncated || presentErr.ToolName != "write" || presentErr.ToolArgsBytes != len(rawSecret) {
		t.Fatalf("present diagnostics: got truncated=%v name=%q bytes=%d, want true/write/%d",
			presentErr.ToolCallTruncated, presentErr.ToolName, presentErr.ToolArgsBytes, len(rawSecret))
	}

	// EnrichOutputTruncatedError fills missing ToolArgsBytes from completion.ToolArgsDiagnostics.
	enriched := modelcall.EnrichOutputTruncatedError(absentErr, modelcall.CompletionRequest{}, modelinfo.Entry{}, &modelcall.Completion{
		ProviderID:          "openai",
		Model:               "gpt-4o",
		FinishReason:        "length",
		ToolCalls:           []api.ToolCall{call},
		ToolArgsDiagnostics: diags,
	})
	if enriched.ToolArgsBytes != len(rawSecret) {
		t.Fatalf("enriched ToolArgsBytes = %d, want %d", enriched.ToolArgsBytes, len(rawSecret))
	}

	// Raw argument content must never appear in error or summary output.
	if strings.Contains(presentErr.Error(), "DO_NOT_EMIT_RAW_ARGUMENT_VALUE") {
		t.Fatalf("error string leaked raw argument payload: %q", presentErr.Error())
	}
	presentSummary := observability.SummarizeLLMCompletionForTools("", []api.ToolCall{call}, nil, diags)
	rawSummaryJSON, err := json.Marshal(presentSummary)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	if strings.Contains(string(rawSummaryJSON), "DO_NOT_EMIT_RAW_ARGUMENT_VALUE") {
		t.Fatalf("summary JSON leaked raw argument payload: %s", rawSummaryJSON)
	}
}

func TestOutputTruncationDiagnosticsRepeatedReadersAndConsumerOrders(t *testing.T) {
	t.Parallel()

	call := api.ToolCall{
		ID:            "call_order_1",
		Name:          "write",
		ArgsTruncated: true,
	}
	diags := map[string]toolcontract.ToolCallArgsDiagnostic{
		call.ID: {RawBytes: 421, ParseOutcome: "truncated"},
	}

	// Order 1: truncation error reader first, then observability summary, then repeated reads.
	errFirst := &failure.ProviderOutputTruncatedError{ProviderID: "openai", Model: "gpt-4o", FinishReason: "length"}
	modelcall.RecordToolCalls(errFirst, []api.ToolCall{call}, diags)
	sumAfterErr := observability.SummarizeLLMCompletionForTools("", []api.ToolCall{call}, nil, diags)

	// Order 2: observability summary first, then truncation error reader, then repeated reads.
	sumFirst := observability.SummarizeLLMCompletionForTools("", []api.ToolCall{call}, nil, diags)
	errAfterSum := &failure.ProviderOutputTruncatedError{ProviderID: "openai", Model: "gpt-4o", FinishReason: "length"}
	modelcall.RecordToolCalls(errAfterSum, []api.ToolCall{call}, diags)

	// Repeated independent readers observe identical results.
	errRepeat := modelcall.NewOutputTruncatedError(
		"openai", "gpt-4o", "length", modelcall.TokenUsage{}, 512, modelinfo.Entry{},
		[]api.ToolCall{call}, diags,
	)
	sumRepeat := observability.SummarizeLLMCompletionForTools("", []api.ToolCall{call}, nil, diags)

	for _, got := range []*failure.ProviderOutputTruncatedError{errFirst, errAfterSum, errRepeat} {
		if got.ToolArgsBytes != 421 {
			t.Fatalf("ToolArgsBytes = %d, want 421", got.ToolArgsBytes)
		}
	}
	for _, s := range []*observability.LLMCompletionCapture{sumAfterErr, sumFirst, sumRepeat} {
		if s == nil || len(s.ToolCalls) != 1 || s.ToolCalls[0].RawArgsBytes == nil || *s.ToolCalls[0].RawArgsBytes != 421 {
			t.Fatalf("summary RawArgsBytes mismatch: %+v", s)
		}
	}
}

func TestOutputTruncationDiagnosticsMalformedAndRepeatedIDs(t *testing.T) {
	t.Parallel()

	// Empty and whitespace-only call IDs cannot match diagnostics and fall back to zero/nil bytes.
	for _, badID := range []string{"", "   "} {
		call := api.ToolCall{ID: badID, Name: "write", ArgsTruncated: true}
		diags := map[string]toolcontract.ToolCallArgsDiagnostic{
			"": {RawBytes: 99, ParseOutcome: "truncated"},
		}
		err := &failure.ProviderOutputTruncatedError{ProviderID: "openai", Model: "gpt-4o", FinishReason: "length"}
		modelcall.RecordToolCalls(err, []api.ToolCall{call}, diags)
		if !err.ToolCallTruncated || err.ToolArgsBytes != 0 {
			t.Fatalf("bad ID %q: got truncated=%v bytes=%d, want true/0", badID, err.ToolCallTruncated, err.ToolArgsBytes)
		}
		sum := observability.SummarizeLLMCompletionForTools("", []api.ToolCall{call}, nil, diags)
		if len(sum.ToolCalls) != 1 || sum.ToolCalls[0].RawArgsBytes != nil {
			t.Fatalf("bad ID %q: expected nil RawArgsBytes in summary, got %+v", badID, sum.ToolCalls)
		}
	}

	// Repeated ID within one response stays scoped to that response and does not leak to another.
	acc := map[int]*providerwire.StreamTool{
		0: {ID: "call_dup", Name: "write"},
		1: {ID: "call_dup", Name: "write"},
	}
	acc[0].Args.WriteString(`{"path":"a.txt","content":"first`)
	acc[1].Args.WriteString(`{"path":"b.txt","content":"second_longer_payload`)
	calls, respDiags := providerwire.CollectToolCallsWithDiagnostics(acc, true, true)
	wantBytes := len(`{"path":"b.txt","content":"second_longer_payload`)
	if got := respDiags["call_dup"].RawBytes; got != wantBytes {
		t.Fatalf("repeated ID within response: diags[call_dup].RawBytes = %d, want %d", got, wantBytes)
	}

	// An independent response with the same ID and no diagnostics sees 0/nil, not wantBytes.
	otherCall := api.ToolCall{ID: "call_dup", Name: "write", ArgsTruncated: true}
	otherErr := modelcall.NewOutputTruncatedError(
		"openai", "gpt-4o", "length", modelcall.TokenUsage{}, 512, modelinfo.Entry{},
		[]api.ToolCall{otherCall}, nil,
	)
	if otherErr.ToolArgsBytes != 0 {
		t.Fatalf("independent response leaked bytes=%d from prior response", otherErr.ToolArgsBytes)
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 collected calls, got %d", len(calls))
	}
}

func TestOutputTruncationDiagnosticsConcurrentSameID(t *testing.T) {
	t.Parallel()

	const workers = 32
	const sharedID = "call_shared_concurrent"

	var wg sync.WaitGroup
	errs := make(chan string, workers*2)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			wantBytes := 100 + idx*17
			call := api.ToolCall{ID: sharedID, Name: "write", ArgsTruncated: true}
			diags := map[string]toolcontract.ToolCallArgsDiagnostic{
				sharedID: {RawBytes: wantBytes, ParseOutcome: "truncated"},
			}
			comp := &modelcall.Completion{
				ProviderID:          "openai",
				Model:               "gpt-4o",
				FinishReason:        "length",
				ToolCalls:           []api.ToolCall{call},
				ToolArgsDiagnostics: diags,
			}

			// Alternate consumer orders across goroutines.
			var truncErr *failure.ProviderOutputTruncatedError
			var summary *observability.LLMCompletionCapture
			if idx%2 == 0 {
				truncErr = modelcall.NewOutputTruncatedError(
					"openai", "gpt-4o", "length", modelcall.TokenUsage{}, 512, modelinfo.Entry{},
					comp.ToolCalls, comp.ToolArgsDiagnostics,
				)
				summary = observability.SummarizeLLMCompletionForTools("", comp.ToolCalls, nil, comp.ToolArgsDiagnostics)
			} else {
				summary = observability.SummarizeLLMCompletionForTools("", comp.ToolCalls, nil, comp.ToolArgsDiagnostics)
				base := &failure.ProviderOutputTruncatedError{ProviderID: "openai", Model: "gpt-4o", FinishReason: "length"}
				truncErr = modelcall.EnrichOutputTruncatedError(base, modelcall.CompletionRequest{}, modelinfo.Entry{}, comp)
			}

			if truncErr.ToolArgsBytes != wantBytes {
				errs <- "truncErr bytes mismatch"
			}
			if len(summary.ToolCalls) != 1 || summary.ToolCalls[0].RawArgsBytes == nil || *summary.ToolCalls[0].RawArgsBytes != wantBytes {
				errs <- "summary bytes mismatch"
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
}

func TestLowOutputCeilingRequiresKnownProviderLimit(t *testing.T) {
	t.Parallel()

	effective, ceiling, low := modelcall.LowOutputCeiling(modelinfo.Entry{MaxTokens: 4096})
	if low || effective != 0 || ceiling != 0 {
		t.Fatalf("unknown provider limit returned effective=%d ceiling=%d low=%v, want 0/0/false", effective, ceiling, low)
	}

	effective, ceiling, low = modelcall.LowOutputCeiling(modelinfo.Entry{MaxTokens: 4096, ProviderMaxTokens: 16384})
	if !low || effective != 4096 || ceiling != 16384 {
		t.Fatalf("known provider limit returned effective=%d ceiling=%d low=%v, want 4096/16384/true", effective, ceiling, low)
	}
}
