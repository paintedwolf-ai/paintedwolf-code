package promptloop_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/loopguard"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type scriptedStepClient struct {
	steps []func(call int, req modelcall.CompletionRequest) *modelcall.Completion
	calls int
}

func (c *scriptedStepClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.calls++
	idx := c.calls - 1
	if idx >= len(c.steps) {
		return &modelcall.Completion{Content: "done"}, nil
	}
	return c.steps[idx](c.calls, req), nil
}

func (c *scriptedStepClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	ch := make(chan modelcall.StreamChunk, 1)
	go func() {
		defer close(ch)
		comp, err := c.Complete(ctx, req)
		if err != nil {
			ch <- modelcall.StreamChunk{Err: err, Done: true}
			return
		}
		ch <- modelcall.StreamChunk{Content: comp.Content, ToolCalls: comp.ToolCalls, ToolArgsDiagnostics: comp.ToolArgsDiagnostics, Done: true}
	}()
	return ch, nil
}

func newRecoveryTestRegistry(t *testing.T, onCommand func(args map[string]any) (string, error)) *toolstest.Registry {
	t.Helper()
	reg := toolstest.NewRegistry()
	testutil.FailErr(t, "register command", reg.RegisterDerived(tools.ToolMeta{
		Name: "command",
		ArgsSchema: map[string]any{
			"type":     "object",
			"required": []string{"command"},
			"properties": map[string]any{
				"command": map[string]any{"type": "string"},
			},
		},
	}, func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
		if onCommand != nil {
			return onCommand(args)
		}
		return "ok: " + fmt.Sprint(args["command"]), nil
	}))
	testutil.FailErr(t, "register git_status", reg.RegisterDerived(tools.ToolMeta{
		Name: "git_status",
		ArgsSchema: map[string]any{
			"type": "object",
		},
	}, func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		return "clean", nil
	}))
	return reg
}

type schemaToolPolicy struct {
	recordingToolPolicy
	reg *toolstest.Registry
}

func (p *schemaToolPolicy) ListForPrompt(context.Context, *api.Session, string) []tools.ToolMeta {
	return p.reg.List()
}

func runRecoveryLoop(t *testing.T, reg *toolstest.Registry, client modelcall.LLMClient) (*store.Repositories, *api.Session, *promptloop.PromptRunResult, error) {
	t.Helper()
	ctx := context.Background()
	msgStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := msgStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	deps := promptloop.StoreDeps(msgStore)
	deps.Model.LLM = client
	deps.Context.Tools = reg
	deps.Context.Policy = &schemaToolPolicy{reg: reg}
	deps.Context.LoadedTools = workersLoaded
	deps.Nudges.DoomLoop = loopguard.NewMemoryDoomLoopGuard()

	loop := promptloop.NewPromptLoopForTest(deps)
	res, runErr := loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   userHistory("run checks"),
		ProfileID: "coordinator",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}},
	})
	return msgStore, sess, res, runErr
}

func TestRepeatedInvalidCommandBoundsDispatchAndReturnsTypedFailure(t *testing.T) {
	var executed int
	reg := newRecoveryTestRegistry(t, func(args map[string]any) (string, error) {
		executed++
		return "ok", nil
	})
	// Replay the historical failure: model keeps sending empty command({}) forever.
	steps := make([]func(int, modelcall.CompletionRequest) *modelcall.Completion, 30)
	for i := range steps {
		idx := i + 1
		steps[i] = func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{
				ToolCalls: []api.ToolCall{{ID: fmt.Sprintf("tc-%d", idx), Name: "command", Args: map[string]any{}}},
			}
		}
	}
	client := &scriptedStepClient{steps: steps}
	msgStore, sess, _, err := runRecoveryLoop(t, reg, client)

	if executed != 0 {
		t.Fatalf("command executed %d times, want 0", executed)
	}
	if client.calls != promptloop.RepeatedInvalidRecoveryThreshold {
		t.Fatalf("model dispatches = %d, want %d (1 initial + 1 correction)", client.calls, promptloop.RepeatedInvalidRecoveryThreshold)
	}
	repeatErr, ok := errors.AsType[*promptloop.RepeatedInvalidToolCallError](err)
	if !ok {
		t.Fatalf("err = %T (%v), want *RepeatedInvalidToolCallError", err, err)
	}
	if !repeatErr.Recoverable() || repeatErr.Tool != "command" || repeatErr.Code != "TOOL_ARGS_INVALID" || repeatErr.ResponseCount != 2 {
		t.Fatalf("unexpected repeatErr: %+v", repeatErr)
	}
	if len(repeatErr.MissingFields) != 1 || repeatErr.MissingFields[0] != "command" {
		t.Fatalf("repeatErr.MissingFields = %v, want [command]", repeatErr.MissingFields)
	}

	// Verify the first rejection (linked to tc-1) gave an actionable correction mentioning the missing field.
	msgs, getErr := msgStore.Transcript.GetMessages(context.Background(), sess.ID)
	testutil.FailErr(t, "get messages", getErr)
	sawFirstRejection := false
	for _, m := range msgs {
		if m.Role == api.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == "tc-1" {
			if m.ToolResult.Outcome != api.ToolResultOutcomeRejected || !strings.Contains(m.Content, "command") {
				t.Fatalf("first rejection (tc-1) = outcome=%q content=%q, want rejected naming 'command'", m.ToolResult.Outcome, m.Content)
			}
			sawFirstRejection = true
			break
		}
	}
	if !sawFirstRejection {
		t.Fatal("expected first TOOL_ARGS_INVALID rejection for tc-1 naming missing required field 'command'")
	}
}

func TestRepeatedInvalidRecoveryAllowsValidCorrectedCommand(t *testing.T) {
	var ranCmd string
	reg := newRecoveryTestRegistry(t, func(args map[string]any) (string, error) {
		ranCmd, _ = args["command"].(string)
		return "passed", nil
	})
	client := &scriptedStepClient{steps: []func(int, modelcall.CompletionRequest) *modelcall.Completion{
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{ToolCalls: []api.ToolCall{{ID: "tc-1", Name: "command", Args: map[string]any{}}}}
		},
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{ToolCalls: []api.ToolCall{{ID: "tc-2", Name: "command", Args: map[string]any{"command": "pytest"}}}}
		},
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{Content: "All tests passed."}
		},
	}}
	_, _, res, err := runRecoveryLoop(t, reg, client)
	testutil.FailErr(t, "runRecoveryLoop", err)
	if ranCmd != "pytest" || res == nil || !strings.Contains(res.LastAssistantContent, "All tests passed") {
		t.Fatalf("ranCmd=%q res=%+v", ranCmd, res)
	}
}

func TestRepeatedInvalidRecoveryCountsParallelCallsAtResponseGranularity(t *testing.T) {
	var ranCmd string
	reg := newRecoveryTestRegistry(t, func(args map[string]any) (string, error) {
		ranCmd, _ = args["command"].(string)
		return "ok", nil
	})
	client := &scriptedStepClient{steps: []func(int, modelcall.CompletionRequest) *modelcall.Completion{
		// Two identical invalid calls in one response must count as 1 response, giving the model its correction turn.
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{ToolCalls: []api.ToolCall{
				{ID: "tc-1a", Name: "command", Args: map[string]any{}},
				{ID: "tc-1b", Name: "command", Args: map[string]any{}},
			}}
		},
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{ToolCalls: []api.ToolCall{{ID: "tc-2", Name: "command", Args: map[string]any{"command": "echo fixed"}}}}
		},
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{Content: "Recovered after parallel invalid response."}
		},
	}}
	_, _, res, err := runRecoveryLoop(t, reg, client)
	testutil.FailErr(t, "runRecoveryLoop", err)
	if ranCmd != "echo fixed" || res == nil {
		t.Fatalf("ranCmd=%q res=%+v", ranCmd, res)
	}
}

func TestRepeatedInvalidRecoveryResetsOnProgressAndAllowsZeroArgTools(t *testing.T) {
	var commands []string
	reg := newRecoveryTestRegistry(t, func(args map[string]any) (string, error) {
		cmd, _ := args["command"].(string)
		commands = append(commands, cmd)
		return "ok", nil
	})
	client := &scriptedStepClient{steps: []func(int, modelcall.CompletionRequest) *modelcall.Completion{
		// Legitimate zero-argument tool sending {}.
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{ToolCalls: []api.ToolCall{{ID: "tc-z1", Name: "git_status", Args: map[string]any{}}}}
		},
		// First invalid command({}).
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{ToolCalls: []api.ToolCall{{ID: "tc-bad1", Name: "command", Args: map[string]any{}}}}
		},
		// Parallel sibling makes genuine progress -> resets invalid recovery streak!
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{ToolCalls: []api.ToolCall{
				{ID: "tc-bad2", Name: "command", Args: map[string]any{}},
				{ID: "tc-good1", Name: "command", Args: map[string]any{"command": "ls"}},
			}}
		},
		// Another invalid command({}) after progress starts a fresh count of 1, not 2!
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{ToolCalls: []api.ToolCall{{ID: "tc-bad3", Name: "command", Args: map[string]any{}}}}
		},
		// Valid command succeeds.
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{ToolCalls: []api.ToolCall{{ID: "tc-good2", Name: "command", Args: map[string]any{"command": "pwd"}}}}
		},
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{Content: "Finished cleanly."}
		},
	}}
	_, _, res, err := runRecoveryLoop(t, reg, client)
	testutil.FailErr(t, "runRecoveryLoop", err)
	if len(commands) != 2 || commands[0] != "ls" || commands[1] != "pwd" {
		t.Fatalf("commands = %v, want [ls pwd]", commands)
	}
	if res == nil || !strings.Contains(res.LastAssistantContent, "Finished cleanly") {
		t.Fatalf("unexpected res: %+v", res)
	}
}

func TestRepeatedInvalidRecoveryThresholdMatchesDoomLoopBudget(t *testing.T) {
	if promptloop.RepeatedInvalidRecoveryThreshold != loopguard.DoomLoopMaxSameCodeRejects {
		t.Fatalf("RepeatedInvalidRecoveryThreshold = %d, want loopguard.DoomLoopMaxSameCodeRejects (%d)",
			promptloop.RepeatedInvalidRecoveryThreshold, loopguard.DoomLoopMaxSameCodeRejects)
	}
}

func TestRepeatedInvalidRecoveryDistinguishesDifferentMalformedAndTruncatedPayloads(t *testing.T) {
	var ranCmd string
	reg := newRecoveryTestRegistry(t, func(args map[string]any) (string, error) {
		ranCmd, _ = args["command"].(string)
		return "ok", nil
	})
	// Consecutive truncated/malformed payloads with nil decoded args but different
	// raw payloads (e.g. shortening a too-large command) must NOT collide as identical.
	tc1 := api.ToolCall{ID: "tc-trunc-long", Name: "command", Args: nil, ArgsTruncated: true}
	tc2 := api.ToolCall{ID: "tc-trunc-shorter", Name: "command", Args: nil, ArgsTruncated: true}
	tc3 := api.ToolCall{ID: "tc-malformed-1", Name: "command", Args: nil, ArgsMalformed: true}
	tc4 := api.ToolCall{ID: "tc-malformed-2", Name: "command", Args: nil, ArgsMalformed: true}

	client := &scriptedStepClient{steps: []func(int, modelcall.CompletionRequest) *modelcall.Completion{
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{
				ToolCalls:           []api.ToolCall{tc1},
				ToolArgsDiagnostics: map[string]toolcontract.ToolCallArgsDiagnostic{tc1.ID: {RawBytes: 500, ParseOutcome: "truncated", RawDigest: "aaaaaaaaaaaaaaaa"}},
			}
		},
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{
				ToolCalls:           []api.ToolCall{tc2},
				ToolArgsDiagnostics: map[string]toolcontract.ToolCallArgsDiagnostic{tc2.ID: {RawBytes: 250, ParseOutcome: "truncated", RawDigest: "bbbbbbbbbbbbbbbb"}},
			}
		},
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{
				ToolCalls:           []api.ToolCall{tc3},
				ToolArgsDiagnostics: map[string]toolcontract.ToolCallArgsDiagnostic{tc3.ID: {RawBytes: 12, ParseOutcome: "malformed", RawDigest: "cccccccccccccccc"}},
			}
		},
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{
				ToolCalls:           []api.ToolCall{tc4},
				ToolArgsDiagnostics: map[string]toolcontract.ToolCallArgsDiagnostic{tc4.ID: {RawBytes: 10, ParseOutcome: "malformed", RawDigest: "dddddddddddddddd"}},
			}
		},
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{ToolCalls: []api.ToolCall{{ID: "tc-ok", Name: "command", Args: map[string]any{"command": "echo short"}}}}
		},
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{Content: "Recovered after shortening payload."}
		},
	}}
	_, _, res, err := runRecoveryLoop(t, reg, client)
	testutil.FailErr(t, "runRecoveryLoop", err)
	if ranCmd != "echo short" || res == nil || !strings.Contains(res.LastAssistantContent, "Recovered") {
		t.Fatalf("ranCmd=%q res=%+v", ranCmd, res)
	}
}

func TestRepeatedInvalidRecoveryIsolatesSimultaneousSessionsWithSharedCallID(t *testing.T) {
	// Two simultaneous sessions reusing the same short host tool-call ID ("call_same")
	// with different malformed raw payloads must not overwrite each other's diagnostics.
	errCh := make(chan error, 2)
	runOne := func(digest1, digest2 string, expectRepeat bool) {
		sent := false
		defer func() {
			if !sent {
				errCh <- fmt.Errorf("worker setup exited before completion")
			}
		}()
		reg := newRecoveryTestRegistry(t, func(args map[string]any) (string, error) {
			return "ok", nil
		})
		tc := api.ToolCall{ID: "call_same", Name: "command", Args: nil, ArgsMalformed: true}
		client := &scriptedStepClient{steps: []func(int, modelcall.CompletionRequest) *modelcall.Completion{
			func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
				return &modelcall.Completion{
					ToolCalls:           []api.ToolCall{tc},
					ToolArgsDiagnostics: map[string]toolcontract.ToolCallArgsDiagnostic{tc.ID: {RawBytes: 12, ParseOutcome: "malformed", RawDigest: digest1}},
				}
			},
			func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
				return &modelcall.Completion{
					ToolCalls:           []api.ToolCall{tc},
					ToolArgsDiagnostics: map[string]toolcontract.ToolCallArgsDiagnostic{tc.ID: {RawBytes: 12, ParseOutcome: "malformed", RawDigest: digest2}},
				}
			},
			func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
				return &modelcall.Completion{Content: "distinct payloads recovered"}
			},
		}}
		_, _, _, err := runRecoveryLoop(t, reg, client)
		if expectRepeat {
			if _, ok := errors.AsType[*promptloop.RepeatedInvalidToolCallError](err); !ok {
				sent = true
				errCh <- fmt.Errorf("expected RepeatedInvalidToolCallError, got %T (%w)", err, err)
				return
			}
		} else if err != nil {
			sent = true
			errCh <- fmt.Errorf("expected clean recovery for distinct digests, got %w", err)
			return
		}
		sent = true
		errCh <- nil
	}

	go runOne("1111111111111111", "1111111111111111", true)
	go runOne("2222222222222222", "3333333333333333", false)
	for range 2 {
		testutil.FailErr(t, "run concurrent recovery session", <-errCh)
	}
}

func TestRepeatedInvalidRecoveryFingerprintIsBoundedDigest(t *testing.T) {
	reg := newRecoveryTestRegistry(t, nil)
	bigArg := strings.Repeat("x", 4096)
	client := &scriptedStepClient{steps: []func(int, modelcall.CompletionRequest) *modelcall.Completion{
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{ToolCalls: []api.ToolCall{{ID: "tc-big-1", Name: "command", Args: map[string]any{"extra": bigArg}}}}
		},
		func(_ int, _ modelcall.CompletionRequest) *modelcall.Completion {
			return &modelcall.Completion{ToolCalls: []api.ToolCall{{ID: "tc-big-2", Name: "command", Args: map[string]any{"extra": bigArg}}}}
		},
	}}
	_, _, _, err := runRecoveryLoop(t, reg, client)
	repeatErr, ok := errors.AsType[*promptloop.RepeatedInvalidToolCallError](err)
	if !ok {
		t.Fatalf("err = %T (%v), want *RepeatedInvalidToolCallError", err, err)
	}
	if len(repeatErr.ArgsFingerprint) != 16 {
		t.Fatalf("ArgsFingerprint = %q (len %d), want bounded 16-char hex digest", repeatErr.ArgsFingerprint, len(repeatErr.ArgsFingerprint))
	}
}
