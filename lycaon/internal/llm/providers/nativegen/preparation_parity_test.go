package nativegen

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type capturedRPCCommand struct {
	Method  string          `json:"method"`
	Request json.RawMessage `json:"request,omitempty"`
}

// rpcCapturePipe intercepts length-prefixed JSON-RPC frames sent to the
// nativegen child process without altering wire bytes.
type rpcCapturePipe struct {
	io.WriteCloser
	mu       sync.Mutex
	buf      bytes.Buffer
	commands []capturedRPCCommand
}

func (p *rpcCapturePipe) Write(b []byte) (int, error) {
	n, err := p.WriteCloser.Write(b)
	if n > 0 {
		p.mu.Lock()
		p.buf.Write(b[:n])
		for {
			snapshot := bytes.NewReader(p.buf.Bytes())
			payload, frameErr := readProtocolFrame(snapshot)
			if frameErr != nil {
				break
			}
			consumed := p.buf.Len() - snapshot.Len()
			p.buf.Next(consumed)
			var env struct {
				Command capturedRPCCommand `json:"command"`
			}
			if json.Unmarshal(payload, &env) == nil {
				p.commands = append(p.commands, env.Command)
			}
		}
		p.mu.Unlock()
	}
	return n, err
}

func (p *rpcCapturePipe) allCommands(method string) []json.RawMessage {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []json.RawMessage
	for _, cmd := range p.commands {
		if cmd.Method == method {
			out = append(out, cmd.Request)
		}
	}
	return out
}

func (p *rpcCapturePipe) lastCommand(t *testing.T, method string) json.RawMessage {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := len(p.commands) - 1; i >= 0; i-- {
		if p.commands[i].Method == method {
			return p.commands[i].Request
		}
	}
	t.Fatalf("no captured %q JSON-RPC command (captured %d commands)", method, len(p.commands))
	return nil
}

func nativeParityTools() []tools.ToolMeta {
	return []tools.ToolMeta{{
		Name:        "read",
		Description: "Read a workspace file by path.",
		ArgsSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string"},
			},
			"required": []string{"path"},
		},
	}}
}

func nativeRootGuidance() api.Message {
	return api.Message{
		ID:        "host-agent-policy-root",
		Role:      api.MessageRoleSystem,
		Content:   "Root AGENTS.md guidance: always run ./task.",
		Origin:    api.MessageOriginProject,
		Authority: api.ContentAuthorityDeveloper,
		TrustTier: api.ContentTrustTierTrusted,
	}
}

func drainStreamUsage(t *testing.T, ch <-chan modelcall.StreamChunk) modelcall.TokenUsage {
	t.Helper()
	var usage modelcall.TokenUsage
	for chunk := range ch {
		testutil.FailErr(t, "stream chunk", chunk.Err)
		if chunk.Usage.Present {
			usage = chunk.Usage
		}
	}
	return usage
}

func TestNativeGenPrefillVsBeginRuntimeParity(t *testing.T) {
	t.Setenv("PW_NATIVEGEN_CONTENT_TOKENS", "1")

	scenarios := []struct {
		name         string
		prefillChunk int
		knownMsgs    []api.Message
		liveExtra    []api.Message
		wantPartial  bool
	}{
		{
			name:         "partial_chunk_with_nonempty_tools_and_root_nested_guidance",
			prefillChunk: 8,
			knownMsgs: []api.Message{
				{Role: api.MessageRoleSystem, Content: "Standing instructions", PromptCacheBreakpoint: api.PromptCacheTierStanding},
				nativeRootGuidance(),
				{Role: api.MessageRoleUser, Content: "First user turn"},
				{Role: api.MessageRoleAssistant, Content: "First assistant reply"},
				{Role: api.MessageRoleUser, Content: "Second user turn"},
				{Role: api.MessageRoleAssistant, Content: "Second assistant reply"},
				{Role: api.MessageRoleUser, Content: "Coalesced user turn", PromptCacheBreakpoint: api.PromptCacheTierHistory},
			},
			liveExtra: []api.Message{
				{Role: api.MessageRoleSystem, Origin: api.MessageOriginProject, Content: "Nested sub/AGENTS.md guidance"},
				{Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: "Volatile board state"},
			},
			wantPartial: true,
		},
		{
			name:         "empty_history_with_root_and_nested_guidance",
			prefillChunk: 8,
			knownMsgs: []api.Message{
				{Role: api.MessageRoleSystem, Content: "Standing instructions", PromptCacheBreakpoint: api.PromptCacheTierStanding},
				nativeRootGuidance(),
				{Role: api.MessageRoleUser, Content: "Initial prompt", PromptCacheBreakpoint: api.PromptCacheTierHistory},
			},
			liveExtra: []api.Message{
				{Role: api.MessageRoleSystem, Origin: api.MessageOriginProject, Content: "Nested sub/AGENTS.md guidance"},
			},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			provider, rt := fixtureProvider(t)
			rt.config.PrefillChunk = sc.prefillChunk
			testutil.FailErr(t, "warm model", rt.Warm(t.Context(), DefaultModelID))

			capPipe := &rpcCapturePipe{WriteCloser: rt.loaded.process.input}
			rt.loaded.process.input = capPipe

			toolSet := nativeParityTools()
			knownReq := modelcall.CompletionRequest{
				Tools:        toolSet,
				ToolProtocol: modelcall.ToolProtocolNative,
				Messages:     sc.knownMsgs,
			}
			prepResult, err := provider.PrepareContext(t.Context(), knownReq)
			testutil.FailErr(t, "PrepareContext", err)

			prepMeasures := capPipe.allCommands("measure")
			if len(prepMeasures) < 1 {
				t.Fatalf("PrepareContext sent %d measure commands, want >= 1", len(prepMeasures))
			}
			for i, raw := range prepMeasures {
				var prepRender renderRequest
				testutil.FailErr(t, "decode prepare measure", json.Unmarshal(raw, &prepRender))
				if len(prepRender.Tools) != len(toolSet) || prepRender.Tools[0].Function.Name != "read" {
					t.Fatalf("prepare measure[%d] tools = %+v, want nonempty read tool", i, prepRender.Tools)
				}
			}
			var prepReq prefixRequest
			testutil.FailErr(t, "decode prepare prefill", json.Unmarshal(capPipe.lastCommand(t, "prepare"), &prepReq))
			if len(prepReq.PromptTokens) != prepResult.PreparedTokens || prepReq.CheckpointTokens <= 0 {
				t.Fatalf("prepare tokens=%d checkpoint=%d result=%+v", len(prepReq.PromptTokens), prepReq.CheckpointTokens, prepResult)
			}
			if (len(prepReq.PromptTokens)-prepReq.CheckpointTokens)%sc.prefillChunk != 0 {
				t.Fatalf("prepared history %d not aligned to PrefillChunk %d", len(prepReq.PromptTokens)-prepReq.CheckpointTokens, sc.prefillChunk)
			}

			liveMsgs := append(append([]api.Message(nil), sc.knownMsgs...), sc.liveExtra...)
			liveReq := modelcall.CompletionRequest{
				Tools:        toolSet,
				ToolProtocol: modelcall.ToolProtocolNative,
				Messages:     liveMsgs,
				MaxTokens:    2,
			}
			ch, err := provider.Stream(t.Context(), liveReq)
			testutil.FailErr(t, "Stream live request", err)
			usage := drainStreamUsage(t, ch)

			allMeasures := capPipe.allCommands("measure")
			if len(allMeasures) <= len(prepMeasures) {
				t.Fatalf("Stream did not emit live measure command (before=%d after=%d)", len(prepMeasures), len(allMeasures))
			}
			var liveRender renderRequest
			testutil.FailErr(t, "decode live measure", json.Unmarshal(capPipe.lastCommand(t, "measure"), &liveRender))
			if len(liveRender.Tools) != len(toolSet) || liveRender.Tools[0].Function.Name != "read" {
				t.Fatalf("live measure tools = %+v, want nonempty read tool", liveRender.Tools)
			}
			var beginReq beginRequest
			testutil.FailErr(t, "decode live begin", json.Unmarshal(capPipe.lastCommand(t, "begin"), &beginReq))

			if prepReq.CheckpointTokens != beginReq.CheckpointTokens {
				t.Fatalf("standing checkpoint diverged: prepare=%d begin=%d", prepReq.CheckpointTokens, beginReq.CheckpointTokens)
			}
			if len(beginReq.PromptTokens) <= len(prepReq.PromptTokens) {
				t.Fatalf("begin prompt (%d) must extend prepared prefix (%d)", len(beginReq.PromptTokens), len(prepReq.PromptTokens))
			}
			if !slices.Equal(prepReq.PromptTokens, beginReq.PromptTokens[:len(prepReq.PromptTokens)]) {
				t.Fatalf("prefill PromptTokens %v != live begin prefix %v", prepReq.PromptTokens, beginReq.PromptTokens[:len(prepReq.PromptTokens)])
			}
			if usage.CacheReadInputTokens != len(prepReq.PromptTokens) {
				t.Fatalf("stream CacheReadInputTokens = %d, want prepared %d", usage.CacheReadInputTokens, len(prepReq.PromptTokens))
			}
			if sc.wantPartial {
				// Independently measure the full known prefix and assert exact maximal
				// PrefillChunk-aligned count with positive history and 0 < remainder < chunk.
				fullKnown, err := prepareRender(knownReq)
				testutil.FailErr(t, "measure full known", err)
				fullKnown.CheckpointMessages = fullKnown.KnownPrefixMessages
				measured, err := rt.measure(t.Context(), fullKnown)
				testutil.FailErr(t, "rt.measure full known", err)
				historyTokens := measured.CheckpointTokens - prepReq.CheckpointTokens
				rem := historyTokens % sc.prefillChunk
				if historyTokens <= sc.prefillChunk || rem <= 0 || rem >= sc.prefillChunk {
					t.Fatalf("partial-chunk fixture must have positive history > chunk and 0 < rem < %d: history=%d rem=%d",
						sc.prefillChunk, historyTokens, rem)
				}
				wantPrepared := prepReq.CheckpointTokens + (historyTokens - rem)
				if len(prepReq.PromptTokens) != wantPrepared {
					t.Fatalf("prepared=%d, want exact maximal aligned %d (standing=%d history=%d chunk=%d)",
						len(prepReq.PromptTokens), wantPrepared, prepReq.CheckpointTokens, historyTokens, sc.prefillChunk)
				}
			}
		})
	}
}
