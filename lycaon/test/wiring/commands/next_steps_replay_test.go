package commands

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// replaySession drives a real host with a scripted model that follows what the
// host offers, the way a reader of the refusal would.
type replaySession struct {
	*commandProgramSession
	config *llm.MockConfig
	calls  int
}

// replay starts a session whose model calls whatever tool the test names next.
func (p *programHost) replay(t *testing.T) *replaySession {
	t.Helper()
	config := &llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "run the program", FollowUpText: "Done."}}}
	base := p.withClient(t, llm.NewMockProvider(config), wire.CreateSessionRequest{}, "")
	base.h.SeedProgress(t, t.Context(), base.session)
	return &replaySession{commandProgramSession: base, config: config}
}

// call submits one tool call and returns its delivered result message. Nobody
// is there to answer, so a call that asks for approval fails the test.
func (s *replaySession) call(t *testing.T, tool string, args map[string]any) *wire.ToolResult {
	t.Helper()
	s.calls++
	callID := fmt.Sprintf("%s%s%d", t.Name(), tool, s.calls)
	s.config.Responses[0].ToolCalls = []llm.MockToolCall{{ID: callID, Name: tool, Args: args}}
	runCommandWithApprovals(t, s.commandProgramSession)
	msgs, err := s.h.Store.Transcript.GetMessages(t.Context(), s.session)
	testutil.FailErr(t, "read transcript", err)
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == wire.MessageRoleTool && msgs[i].ToolResult != nil && msgs[i].ToolResult.ToolCallID == callID && msgs[i].ToolResult.Tool == tool {
			return msgs[i].ToolResult
		}
	}
	t.Fatalf("no result for %s (%s)", tool, callID)
	return nil
}

func nextCalls(t *testing.T, result *wire.ToolResult) []toolreach.Call {
	t.Helper()
	var out []toolreach.Call
	for _, feedback := range result.Feedback {
		raw, present := feedback.Details[wire.ToolFeedbackNextCalls]
		if !present {
			continue
		}
		encoded, err := json.Marshal(raw)
		testutil.FailErr(t, "encode next calls", err)
		var calls []toolreach.Call
		testutil.FailErr(t, "decode next calls", json.Unmarshal(encoded, &calls))
		out = append(out, calls...)
	}
	return out
}

func TestOfferedCallsWorkWhenFollowed(t *testing.T) {
	p := newProgramHost(t)
	t.Run("an image call on a directory offers a listing that runs", func(t *testing.T) {
		s := p.replay(t)
		testutil.FailErr(t, "seed directory", os.Mkdir(filepath.Join(s.dir, "sub.png"), 0o755))
		result := s.call(t, "view_image", map[string]any{"path": "sub.png"})
		calls := nextCalls(t, result)
		if len(calls) != 1 || calls[0].Partial || calls[0].Tool != toolreach.ProgramTool || calls[0].Program != "ls" || calls[0].Args[toolreach.ProgramTool] != "ls sub.png" {
			t.Fatalf("next calls = %+v, want one exact listing of sub.png; feedback %+v", calls, result.Feedback)
		}
		if ran := s.call(t, calls[0].Tool, calls[0].Args); ran.Outcome != wire.ToolResultOutcomeCompleted {
			t.Fatalf("offered listing outcome = %s, want completed: %+v", ran.Outcome, ran.Feedback)
		}
	})
	t.Run("a restore with no history offers a history call that runs once finished", func(t *testing.T) {
		s := p.replay(t)
		result := s.call(t, "restore_version", map[string]any{"path": "notes.txt"})
		calls := nextCalls(t, result)
		if len(calls) != 1 || calls[0].Tool != "source_history" || !calls[0].Partial {
			t.Fatalf("next calls = %+v, want one partial source_history call; feedback %+v", calls, result.Feedback)
		}
		if calls[0].Args["mode"] != "effects" {
			t.Fatalf("offered history call args = %+v, want mode=effects", calls[0].Args)
		}
		if _, hasPath := calls[0].Args["path"]; hasPath {
			t.Fatalf("partial effects offer unexpectedly supplied path: %+v", calls[0].Args)
		}
		// Calling the partial effects offer unchanged (without path) must be rejected.
		if incomplete := s.call(t, calls[0].Tool, calls[0].Args); incomplete.Outcome != wire.ToolResultOutcomeRejected {
			t.Fatalf("uncompleted partial effects call outcome = %s, want rejected: %+v", incomplete.Outcome, incomplete.Feedback)
		}
		args := map[string]any{}
		for k, v := range calls[0].Args {
			args[k] = v
		}
		args["path"] = "notes.txt"
		if ran := s.call(t, calls[0].Tool, args); ran.Outcome != wire.ToolResultOutcomeCompleted {
			t.Fatalf("offered history call outcome = %s, want completed: %+v", ran.Outcome, ran.Feedback)
		}
	})
}

// Advisories raised by a native operation reach the reader through command.
func TestProgramOperationAdvisoriesReachTheReader(t *testing.T) {
	s := newProgramHost(t).replay(t)
	testutil.FailErr(t, "seed editorconfig", os.WriteFile(filepath.Join(s.dir, ".editorconfig"), []byte("root = true\n[*]\ntrim_trailing_whitespace = true\n"), 0o644))
	s.h.SeedDeliveredEditorReads(t, s.session, "notes.txt")
	result := s.call(t, "command", map[string]any{"command": "edit --path notes.txt --old-string 'first note' --new-string 'first note  '"})
	if result.Outcome == wire.ToolResultOutcomeRejected {
		t.Fatalf("write form refused: %+v", result.Feedback)
	}
	var codes []string
	for _, feedback := range result.Feedback {
		codes = append(codes, feedback.Code)
	}
	found := false
	for _, code := range codes {
		found = found || code == "EDITORCONFIG_MISMATCH"
	}
	if !found {
		t.Fatalf("advisory did not reach the reader: %v", codes)
	}
}
