package promptloop_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A cut-off reply takes one path, whatever the provider. These shapes are what
// an adapter sees on the wire when output stops at the limit.
type truncationShape int

const (
	cutMidArguments truncationShape = iota
	cutInHeader
	providerClosedCall
	proseOnly
)

var truncationShapes = []truncationShape{cutMidArguments, cutInHeader, providerClosedCall, proseOnly}

func (s truncationShape) cutCall() bool { return s == cutMidArguments || s == cutInHeader }

func (s truncationShape) carriesCall() bool { return s != proseOnly }

// truncationClient cuts the first cuts replies off in shape and then answers.
// Like the hosted adapters, it reports a cut through modelcall's constructor
// from the calls the wire carried.
type truncationClient struct {
	sequentialLLMClient
	provider string
	shape    truncationShape
	cuts     int
}

func (c *truncationClient) Stream(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	c.requests = append(c.requests, req)
	ch := make(chan modelcall.StreamChunk, 2)
	defer close(ch)
	if len(c.requests) > c.cuts {
		ch <- modelcall.StreamChunk{ProviderID: c.provider, Model: "fixture", Content: "Done.", FinishReason: "stop", Done: true}
		return ch, nil
	}
	terminal := modelcall.StreamChunk{ProviderID: c.provider, Model: "fixture", FinishReason: "length", Done: true}
	switch c.shape {
	case cutMidArguments:
		call := api.ToolCall{ID: "cut-" + c.provider, Name: "read", ArgsTruncated: true}
		call.SetTruncatedArgsBytes(12)
		terminal.ToolCalls = []api.ToolCall{call}
	case cutInHeader:
		terminal.ToolCalls = []api.ToolCall{{ID: "header-" + c.provider, ArgsTruncated: true}}
	case providerClosedCall:
		terminal.ToolCalls = []api.ToolCall{{ID: "closed", Name: "read", Args: map[string]any{"path": "notes.txt"}}}
		ch <- terminal
		return ch, nil
	case proseOnly:
		ch <- modelcall.StreamChunk{ProviderID: c.provider, Model: "fixture", Content: "An unfinished sentence"}
	}
	terminal.Err = modelcall.NewOutputTruncatedError(c.provider, "fixture", "length", modelcall.TokenUsage{}, 64, modelinfo.Entry{}, terminal.ToolCalls)
	ch <- terminal
	return ch, nil
}

type truncationResult struct {
	requests  int
	retried   bool
	outcome   promptresult.Outcome
	truncated promptresult.OutputTruncatedOutcome
}

func runTruncation(t *testing.T, st *store.Repositories, provider string, shape truncationShape, cuts int) truncationResult {
	t.Helper()
	client := &truncationClient{provider: provider, shape: shape, cuts: cuts}
	deps := promptloop.StoreDeps(st)
	deps.Model.LLM = client
	deps.Context.Policy = &recordingToolPolicy{}
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	result, err := promptloop.NewPromptLoopForTest(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, History: userHistory("Read notes.txt."), ProfileID: "coordinator",
	})
	testutil.FailErr(t, "run truncated turn", err)
	out := truncationResult{requests: len(client.requests), outcome: result.Outcome}
	if len(client.requests) > 1 {
		retry := client.requests[1].Messages
		out.retried = len(retry) > 0 && retry[len(retry)-1].Kind == api.MessageKindHostNudge
	}
	if result.OutputTruncated != nil {
		out.truncated = *result.OutputTruncated
		out.truncated.ProviderID, out.truncated.Model, out.truncated.NoticeMessageID = "", "", ""
	}
	return out
}

// factsMatch reports whether the stored outcome says what the wire carried: a
// cut call is named when known, and a reply with any call ran none of them.
func factsMatch(shape truncationShape, got promptresult.OutputTruncatedOutcome) bool {
	wantTool := ""
	if shape == cutMidArguments {
		wantTool = "read"
	}
	return got.ToolCallTruncated == shape.cutCall() && got.NoCallsReleased == shape.carriesCall() &&
		got.ToolName == wantTool && got.NoAutomaticRetry == (shape == providerClosedCall)
}

func TestTruncationOutcomeDependsOnlyOnTypedFacts(t *testing.T) {
	kinds := llm.ProviderKinds()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	for _, shape := range truncationShapes {
		for _, cuts := range []int{1, 2} {
			reference := runTruncation(t, st, kinds[0], shape, cuts)
			retryAllowed := shape != providerClosedCall
			wantRequests := 1
			if retryAllowed {
				wantRequests = 2
			}
			ended := !retryAllowed || cuts > 1
			if reference.requests != wantRequests || reference.retried != retryAllowed ||
				(reference.outcome == promptresult.OutcomeOutputTruncated) != ended ||
				ended && !factsMatch(shape, reference.truncated) {
				t.Fatalf("shape %d after %d cuts: %+v", shape, cuts, reference)
			}
			for _, kind := range kinds[1:] {
				if got := runTruncation(t, st, kind, shape, cuts); got != reference {
					t.Fatalf("provider %s, shape %d after %d cuts: %+v, want %+v", kind, shape, cuts, got, reference)
				}
			}
		}
	}
}
