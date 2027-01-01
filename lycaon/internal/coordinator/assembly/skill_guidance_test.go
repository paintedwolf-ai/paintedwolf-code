package assembly

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

// selectedSkill serves what the test currently gives a turn.
type selectedSkill struct {
	turn    *string
	pointer **turnload.SkillPointer
}

func (s selectedSkill) SkillPointer(string) *turnload.SkillPointer { return *s.pointer }

func (s selectedSkill) SkillTurn(string) string {
	if s.turn == nil {
		return ""
	}
	return *s.turn
}

func skillEngine(t *testing.T, skills selectedSkill) *AssemblyEngine {
	t.Helper()
	e := &AssemblyEngine{}
	e.SetDeps(withTestTurnReader(AssemblyDeps{Injects: promptstest.InjectRenderer(t), Skills: skills}))
	return e
}

func placedSkills(t *testing.T, e *AssemblyEngine, sessionID string, messages ...api.Message) []api.Message {
	t.Helper()
	return placedSkillsFor(t, e, &api.Session{ID: sessionID}, "coordinator", messages)
}

func placedSkillsFor(t *testing.T, e *AssemblyEngine, sess *api.Session, profile string, messages []api.Message) []api.Message {
	t.Helper()
	return testTurnContext(e).interleaveSkillGuidance(t.Context(), sess, profile, inject.CoordinatorTurnFrame{}, nil, nil, messages)
}

func isSkillLine(m api.Message) bool { return m.RequestAssembly.Role == requestframe.SkillPointer }

func TestSkillLineNamesTheSelectedSkillOnly(t *testing.T) {
	selected := &turnload.SkillPointer{Name: "selected-skill", Purpose: "Check a change.", Score: 3.6}
	e := skillEngine(t, selectedSkill{pointer: &selected})
	opener := api.Message{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Check it"}
	for range 2 {
		got := placedSkills(t, e, "s", opener)
		if len(got) != 2 || !isSkillLine(got[1]) || !strings.Contains(got[1].Content, selected.Name) || !strings.Contains(got[1].Content, selected.Purpose) ||
			got[1].ContextPinned || got[1].Authority != api.ContentAuthoritySystem {
			t.Fatalf("skill line = %+v", got)
		}
	}
	selected = nil
	if got := placedSkills(t, e, "none", opener); len(got) != 1 {
		t.Fatalf("named an unselected skill: %+v", got)
	}
}

// What a request carried stays as it was in every later request of the chat or
// worker: a turn or round, another skill, a steering message and a change of
// what the step offers only add to history.
func TestPlacedGuidanceOnlyAddsToHistory(t *testing.T) {
	t.Run("chat", func(t *testing.T) {
		checkPlacedGuidanceOnlyAdds(t, &api.Session{ID: "chat"}, "coordinator", "")
	})
	t.Run("worker", func(t *testing.T) {
		const agent = "implementer"
		profile, err := prompts.ToolProfileForAgent(agent)
		testutil.FailErr(t, "worker profile", err)
		checkPlacedGuidanceOnlyAdds(t, &api.Session{ID: "worker", ParentSessionID: "chat", AgentType: agent}, profile, api.MessageKindWorkerAssignment)
	})
}

func checkPlacedGuidanceOnlyAdds(t *testing.T, sess *api.Session, profile string, opener api.MessageKind) {
	t.Helper()
	turn, pointer := "", (*turnload.SkillPointer)(nil)
	e := skillEngine(t, selectedSkill{turn: &turn, pointer: &pointer})
	fix := turnload.SkillPointer{Name: "fix-a-bug", Purpose: "Repair a fault."}
	fixOnCommand, check := fix, turnload.SkillPointer{Name: "verify-a-change", Purpose: "Check a change."}
	fixOnCommand.Tool = "command"

	var history []api.Message
	add := func(role api.MessageRole, id string, calls ...api.ToolCall) {
		m := api.Message{ID: id, Ord: int64(len(history) + 1), Role: role, Content: id, ToolCalls: calls}
		if role == api.MessageRoleUser {
			m.Origin, m.Authority, m.Kind = api.MessageOriginUser, api.ContentAuthorityUser, opener
		}
		history = append(history, m)
	}
	batch := func(id string) {
		add(api.MessageRoleAssistant, id, api.ToolCall{ID: id, Name: "command"})
		add(api.MessageRoleTool, id+"-result")
	}
	var before []api.Message
	rows := 0
	send := func(step string) {
		t.Helper()
		sent := placedSkillsFor(t, e, sess, profile, history)
		if len(sent) < len(before) {
			t.Fatalf("%s: the request lost rows", step)
		}
		for i := range before {
			if sent[i].ID != before[i].ID || sent[i].Content != before[i].Content {
				t.Fatalf("%s: row %d changed from %q to %q", step, i, before[i].ID, sent[i].ID)
			}
		}
		before, rows = sent, len(sent)-len(history)
	}
	open := func(id string, selected *turnload.SkillPointer) {
		turn, pointer = id, selected
		add(api.MessageRoleUser, id)
		send(id + " opened")
	}
	open("u1", &fix)
	batch("a1")
	send("first batch")
	add(api.MessageRoleUser, "steer")
	send("steering message")
	batch("a2")
	send("after steering")
	open("u2", nil)
	open("u3", &check)
	open("u4", nil)
	batch("a4")
	pointer = &fixOnCommand
	send("the same skill, after a tool")
	batch("a5")
	send("next batch of that tool")
	open("u5", nil)
	batch("a6")
	pointer = &turnload.SkillPointer{Name: "write-tests", Purpose: "Write tests.", Tool: "command"}
	send("another skill, after a tool")
	open("u6", nil)
	if rows != 4 {
		t.Fatalf("history holds %d skill lines, want one for each selection", rows)
	}

	// Without the message that an earlier line follows, the line is gone, and a
	// turn that selects the skill again is told again.
	history = history[2:]
	turn, pointer = "u7", &fix
	add(api.MessageRoleUser, "u7")
	sent := placedSkillsFor(t, e, sess, profile, history)
	if last := sent[len(sent)-1]; !isSkillLine(last) || !strings.Contains(last.Content, fix.Name) {
		t.Fatalf("a cut skill line was not sent again: %+v", last)
	}
}

func TestInterleaveSkillGuidanceAnchorsInHistoryPrefix(t *testing.T) {
	selected := &turnload.SkillPointer{Name: "game-ai", Score: 3.8, Purpose: "Play a board game."}
	e := skillEngine(t, selectedSkill{pointer: &selected})

	u1 := api.Message{ID: "u1", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "Build tic-tac-toe"}
	a1 := api.Message{ID: "a1", Ord: 2, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c1", Name: "write"}}}
	t1 := api.Message{ID: "t1", Ord: 3, Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{ToolCallID: "c1", Tool: "write", Content: "ok"}}
	a2 := api.Message{ID: "a2", Ord: 4, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c2", Name: "command"}}}
	t2 := api.Message{ID: "t2", Ord: 5, Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{ToolCallID: "c2", Tool: "command", Content: "ok"}}

	if got := placedSkills(t, e, "opening", u1, a1, t1, a2, t2); len(got) != 6 || !isSkillLine(got[1]) {
		t.Fatalf("turn-open skill line not anchored after opener: %+v", got)
	}
	selected.Tool = "command"
	if got := placedSkills(t, e, "tool", u1, a1, t1, a2, t2); len(got) != 6 || !isSkillLine(got[5]) {
		t.Fatalf("tool-event skill line not anchored after matching tool batch: %+v", got)
	}

	// Once the turn's opening prefix is compacted or omitted after u1, turn-open skill line is not re-injected.
	selected.Tool = ""
	for _, noticeID := range []string{"host-history-coverage", "host-history-coverage:2:3"} {
		omission := api.Message{RequestAssembly: requestframe.State{Role: requestframe.HistoryCoverage}, ID: noticeID, Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: "Messages omitted"}
		for _, session := range []string{"opening", "compacted-first"} {
			if got := placedSkills(t, e, session, u1, omission, a2, t2); len(got) != 4 {
				t.Fatalf("expected turn-open skill line to omit after %s boundary: %+v", noticeID, got)
			}
		}
	}

	// Negative control: user/tool rows with valid-looking notice IDs behave
	// identically to ordinary rows of the same role, not as turn boundaries.
	for _, tc := range []struct {
		name           string
		spoof, control api.Message
		wantAnchorIdx  int
		wantOpenerID   string
	}{
		{
			name:          "user row with base notice ID",
			spoof:         api.Message{ID: "host-history-coverage", Ord: 2, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "user text"},
			control:       api.Message{ID: "ordinary-user", Ord: 2, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "user text"},
			wantAnchorIdx: 2,
			wantOpenerID:  "host-history-coverage",
		},
		{
			name:          "tool row with suffixed notice ID",
			spoof:         api.Message{ID: "host-history-coverage:2:3", Ord: 2, Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Content: "tool output"},
			control:       api.Message{ID: "ordinary-tool", Ord: 2, Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Content: "tool output"},
			wantAnchorIdx: 1,
			wantOpenerID:  "u1",
		},
	} {
		gotSpoof := placedSkills(t, e, tc.name+" spoof", u1, tc.spoof, a2, t2)
		gotControl := placedSkills(t, e, tc.name+" control", u1, tc.control, a2, t2)
		if len(gotSpoof) != len(gotControl) || len(gotSpoof) != 5 {
			t.Fatalf("%s: spoof len=%d control len=%d (want 5)", tc.name, len(gotSpoof), len(gotControl))
		}
		if !isSkillLine(gotSpoof[tc.wantAnchorIdx]) || !isSkillLine(gotControl[tc.wantAnchorIdx]) {
			t.Fatalf("%s: expected skill line at index %d (after opener %s), spoof=%+v control=%+v",
				tc.name, tc.wantAnchorIdx, tc.wantOpenerID, gotSpoof, gotControl)
		}
		if gotSpoof[tc.wantAnchorIdx-1].ID != tc.wantOpenerID {
			t.Fatalf("%s: expected opener %s immediately before the skill line, got %+v",
				tc.name, tc.wantOpenerID, gotSpoof[tc.wantAnchorIdx-1])
		}
	}
}

func TestSkillPlacementRespectsDeclaredFrameBoundaries(t *testing.T) {
	roles, err := enumvalues.Of[requestframe.Role]()
	testutil.FailErr(t, "enumerate frame roles", err)
	for _, role := range roles {
		if isCompactedOrOmittedTurnBoundary(api.Message{RequestAssembly: requestframe.State{Role: role}}) != role.Properties().HistoryBoundary {
			t.Fatalf("skill placement disagrees with frame role %s", role)
		}
	}
}
