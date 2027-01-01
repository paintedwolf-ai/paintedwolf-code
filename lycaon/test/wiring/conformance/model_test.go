package conformance_test

import (
	"context"
	"encoding/json"
	"regexp"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/commandconformance"
	"github.com/lycaon/lycaon/test/wiring"
)

// caseModel routes each session to its own fixture client.
type caseModel struct {
	mu      sync.RWMutex
	clients map[string]modelcall.LLMClient
}

// use answers the case's prompt with its program, or with every step of turn.
func (m *caseModel) use(t *testing.T, sessionID string, c commandconformance.Case, turn []wiring.CitableStep) func() {
	t.Helper()
	args := map[string]any{"command": c.Program}
	if c.CapabilityRequest != "" {
		var request map[string]any
		testutil.FailErr(t, "decode case capability request", json.Unmarshal([]byte(c.CapabilityRequest), &request))
		args["capability_request"] = request
	}
	var client modelcall.LLMClient = llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern:      "^" + regexp.QuoteMeta("run case "+c.ID) + "$",
		ToolCalls:    []llm.MockToolCall{{ID: "call-" + c.ID, Name: "command", Args: args}},
		FollowUpText: "Case finished.",
	}}})
	if len(turn) > 0 {
		client = &wiring.CitableScriptLLM{Steps: turn}
	}
	m.mu.Lock()
	m.clients[sessionID] = client
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		delete(m.clients, sessionID)
		m.mu.Unlock()
	}
}

func (m *caseModel) clientFor(sessionID string) modelcall.LLMClient {
	m.mu.RLock()
	client := m.clients[sessionID]
	m.mu.RUnlock()
	if client == nil {
		return llm.NewMockProvider(nil)
	}
	return client
}

func (m *caseModel) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return m.clientFor(req.Debug.SessionID).Complete(ctx, req)
}

func (m *caseModel) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return m.clientFor(req.Debug.SessionID).Stream(ctx, req)
}
