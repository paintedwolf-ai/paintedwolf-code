package openaicompat

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestArgumentDecoderBoundaryDistinctions(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		lengthCap bool
		malformed bool
		truncated bool
		nilArgs   bool
		outcome   string
	}{
		{name: "absent", raw: "", malformed: false, truncated: false, nilArgs: true, outcome: observability.ToolArgsOutcomeAbsent},
		{name: "json-null", raw: "null", malformed: true, truncated: false, nilArgs: true, outcome: observability.ToolArgsOutcomeNull},
		{name: "literal-empty-object", raw: "{}", malformed: false, truncated: false, nilArgs: false, outcome: observability.ToolArgsOutcomeEmptyObject},
		{name: "malformed-json", raw: "{", malformed: true, truncated: false, nilArgs: true, outcome: observability.ToolArgsOutcomeMalformed},
		{name: "truncated-json", raw: "{", lengthCap: true, malformed: false, truncated: true, nilArgs: true, outcome: observability.ToolArgsOutcomeTruncated},
		{name: "valid-object", raw: `{"command":"pwd"}`, malformed: false, truncated: false, nilArgs: false, outcome: observability.ToolArgsOutcomeObject},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			call := toolCallWire{ID: "wire-1", Function: functionCallWire{Name: "command", Arguments: tc.raw}}

			complete, completeDiag := toolCallFromWireWithDiag(call, tc.lengthCap)
			assertDecodedCall(t, "complete", complete, completeDiag, tc.raw, tc.malformed, tc.truncated, tc.nilArgs, tc.outcome)

			acc := map[int]*providerwire.StreamTool{}
			if err := mergeStreamToolDeltas(acc, []toolCallWire{call}); err != nil {
				t.Fatalf("mergeStreamToolDeltas: %v", err)
			}
			streamCalls, streamDiags := providerwire.CollectToolCallsWithDiagnostics(acc, tc.lengthCap, true)
			stream := streamCalls[0]
			assertDecodedCall(t, "stream", stream, streamDiags[stream.ID], tc.raw, tc.malformed, tc.truncated, tc.nilArgs, tc.outcome)
		})
	}
}

func assertDecodedCall(t *testing.T, surface string, got api.ToolCall, diag toolcontract.ToolCallArgsDiagnostic, raw string, wantMalformed, wantTruncated, wantNilArgs bool, wantOutcome string) {
	t.Helper()
	if got.ArgsMalformed != wantMalformed {
		t.Fatalf("%s: ArgsMalformed = %t, want %t", surface, got.ArgsMalformed, wantMalformed)
	}
	if got.ArgsTruncated != wantTruncated {
		t.Fatalf("%s: ArgsTruncated = %t, want %t", surface, got.ArgsTruncated, wantTruncated)
	}
	if (got.Args == nil) != wantNilArgs {
		t.Fatalf("%s: Args==nil is %t, want %t (args=%#v)", surface, got.Args == nil, wantNilArgs, got.Args)
	}
	if diag.RawBytes != len(raw) {
		t.Fatalf("%s: diag.RawBytes = %d, want %d", surface, diag.RawBytes, len(raw))
	}
	if diag.ParseOutcome != wantOutcome {
		t.Fatalf("%s: diag.ParseOutcome = %q, want %q", surface, diag.ParseOutcome, wantOutcome)
	}
}

func TestOpenRouterRouteAttribution(t *testing.T) {
	t.Run("complete", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"gen-complete-1","provider":"Morph","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
		}))
		defer server.Close()
		p := newFixtureProvider(t, "openrouter-1", server.URL, "test", []modelinfo.Entry{{ID: "fixture"}})
		p.profile = providerprofile.Openrouter()
		ans, err := p.Complete(t.Context(), modelcall.CompletionRequest{Model: "fixture", Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}})
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if ans.RouteProvider != "Morph" || ans.GenerationID != "gen-complete-1" {
			t.Fatalf("got route=(%q,%q), want (Morph,gen-complete-1)", ans.RouteProvider, ans.GenerationID)
		}
	})

	t.Run("stream-sse-interrupted", func(t *testing.T) {
		longProvider := strings.Repeat("P", 200)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"id\":\"gen-sse-2\",\"provider\":%q,\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n", longProvider)
			fmt.Fprint(w, "data: {\"error\":{\"message\":\"upstream disconnect\",\"code\":503}}\n\n")
		}))
		defer server.Close()
		p := newFixtureProvider(t, "openrouter-1", server.URL, "test", []modelinfo.Entry{{ID: "fixture"}})
		p.profile = providerprofile.Openrouter()
		stream, err := p.Stream(t.Context(), modelcall.CompletionRequest{Model: "fixture", Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		var last modelcall.StreamChunk
		for chunk := range stream {
			last = chunk
		}
		if last.Err == nil {
			t.Fatal("expected stream error on interrupted SSE")
		}
		if last.GenerationID != "gen-sse-2" {
			t.Fatalf("GenerationID = %q, want gen-sse-2", last.GenerationID)
		}
		if len(last.RouteProvider) != maxRouteMetaBytes {
			t.Fatalf("len(RouteProvider) = %d, want bounded %d", len(last.RouteProvider), maxRouteMetaBytes)
		}
	})
}

func TestOutputLimitFinishReasonRecognizedAcrossAllResponsePaths(t *testing.T) {
	const jsonPayload = `{"id":"gen-1","choices":[{"message":{"role":"assistant","tool_calls":[{"id":"tc-1","type":"function","function":{"name":"edit","arguments":"{\"path\":\"a.go\",\"content\":\"unterminated"}}]},"finish_reason":"max_tokens"}]}`

	t.Run("complete", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, jsonPayload)
		}))
		defer server.Close()
		p := newFixtureProvider(t, "compat-1", server.URL, "test", []modelinfo.Entry{{ID: "fixture"}})
		ans, err := p.Complete(t.Context(), modelcall.CompletionRequest{Model: "fixture", Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}})
		var truncErr *failure.ProviderOutputTruncatedError
		if !errors.As(err, &truncErr) {
			t.Fatalf("Complete err = %v, want ProviderOutputTruncatedError", err)
		}
		if ans == nil || len(ans.ToolCalls) != 1 || !ans.ToolCalls[0].ArgsTruncated || ans.ToolCalls[0].ArgsMalformed {
			t.Fatalf("Complete tool calls = %+v, want ArgsTruncated=true ArgsMalformed=false", ans)
		}
	})

	t.Run("stream-json-fallback", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, jsonPayload)
		}))
		defer server.Close()
		p := newFixtureProvider(t, "compat-1", server.URL, "test", []modelinfo.Entry{{ID: "fixture"}})
		stream, err := p.Stream(t.Context(), modelcall.CompletionRequest{Model: "fixture", Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		var last modelcall.StreamChunk
		for chunk := range stream {
			last = chunk
		}
		var truncErr *failure.ProviderOutputTruncatedError
		if !errors.As(last.Err, &truncErr) {
			t.Fatalf("Stream(JSON) err = %v, want ProviderOutputTruncatedError", last.Err)
		}
		if len(last.ToolCalls) != 1 || !last.ToolCalls[0].ArgsTruncated || last.ToolCalls[0].ArgsMalformed {
			t.Fatalf("Stream(JSON) tool calls = %+v, want ArgsTruncated=true ArgsMalformed=false", last.ToolCalls)
		}
	})

	t.Run("stream-sse", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"gen-sse\",\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc-1\",\"type\":\"function\",\"function\":{\"name\":\"edit\",\"arguments\":\"{\\\"path\\\":\\\"a.go\\\",\\\"content\\\":\\\"unterminated\"}}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"gen-sse\",\"choices\":[{\"delta\":{},\"finish_reason\":\"max_tokens\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer server.Close()
		p := newFixtureProvider(t, "compat-1", server.URL, "test", []modelinfo.Entry{{ID: "fixture"}})
		stream, err := p.Stream(t.Context(), modelcall.CompletionRequest{Model: "fixture", Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		var last modelcall.StreamChunk
		for chunk := range stream {
			last = chunk
		}
		var truncErr *failure.ProviderOutputTruncatedError
		if !errors.As(last.Err, &truncErr) {
			t.Fatalf("Stream(SSE) err = %v, want ProviderOutputTruncatedError", last.Err)
		}
		if len(last.ToolCalls) != 1 || !last.ToolCalls[0].ArgsTruncated || last.ToolCalls[0].ArgsMalformed {
			t.Fatalf("Stream(SSE) tool calls = %+v, want ArgsTruncated=true ArgsMalformed=false", last.ToolCalls)
		}
	})
}
