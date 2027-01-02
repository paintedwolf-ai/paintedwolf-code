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
	preload **turnload.SkillPreload
	pointer **turnload.SkillRank
}

func (s selectedSkill) SkillPreload(string) *turnload.SkillPreload { return *s.preload }

func (s selectedSkill) SkillPointer(string) *turnload.SkillRank {
	if s.pointer == nil {
		return nil
	}
	return *s.pointer
}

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

func isProcedure(m api.Message) bool { return m.RequestAssembly.Role == requestframe.SkillProcedure }

func TestSkillPreloadInjectUsesRenderedProcedureWithoutRoster(t *testing.T) {
	selected := &turnload.SkillPreload{Name: "selected-skill", Score: 3.6, Body: "Run the targeted check."}
	e := skillEngine(t, selectedSkill{preload: &selected})
	opener := api.Message{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Check it"}
	for range 2 {
		got := placedSkills(t, e, "s", opener)
		if len(got) != 2 || !strings.Contains(got[1].Content, selected.Body) || got[1].ContextPinned || got[1].Authority != api.ContentAuthoritySystem {
			t.Fatalf("procedure = %+v", got)
		}
	}
	selected.Resources = []string{"references/guide.md"}
	if got := placedSkills(t, e, "with-resources", opener); len(got) != 2 || !strings.Contains(got[1].Content, selected.Resources[0]) {
		t.Fatalf("procedure with resources = %+v", got)
	}
	selected = nil
	if got := placedSkills(t, e, "none", opener); len(got) != 1 {
		t.Fatalf("injected an unselected skill: %+v", got)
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
	turn, preload, pointer := "", (*turnload.SkillPreload)(nil), (*turnload.SkillRank)(nil)
	e := skillEngine(t, selectedSkill{turn: &turn, preload: &preload, pointer: &pointer})
	fix := turnload.SkillPreload{Name: "fix-a-bug", Body: "Reproduce it first."}
	fixOnCommand, check := fix, turnload.SkillPreload{Name: "verify-a-change", Body: "Run the targeted check."}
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
	procedures, rows := 0, 0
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
		before, procedures, rows = sent, 0, len(sent)-len(history)
		for _, m := range sent {
			if isProcedure(m) {
				procedures++
			}
		}
	}
	open := func(id string, selected *turnload.SkillPreload, named *turnload.SkillRank) {
		turn, preload, pointer = id, selected, named
		add(api.MessageRoleUser, id)
		send(id + " opened")
	}
	open("u1", &fix, nil)
	batch("a1")
	send("first batch")
	add(api.MessageRoleUser, "steer")
	send("steering message")
	batch("a2")
	send("after steering")
	open("u2", nil, nil)
	open("u3", &check, nil)
	open("u4", nil, nil)
	batch("a4")
	preload = &fixOnCommand
	send("the same skill, after a tool")
	batch("a5")
	send("next batch of that tool")
	open("u5", nil, nil)
	batch("a6")
	pointer = &turnload.SkillRank{Name: "write-tests"}
	send("a skill named in one line")
	open("u6", nil, nil)
	if procedures != 2 || rows != 4 {
		t.Fatalf("history holds %d procedures in %d rows, want each body once and one line for each other selection", procedures, rows)
	}

	// Without the message that an earlier procedure follows, its text is gone,
	// and a turn that selects it again receives it again.
	history = history[2:]
	turn, preload, pointer = "u7", &fix, nil
	add(api.MessageRoleUser, "u7")
	sent := placedSkillsFor(t, e, sess, profile, history)
	if last := sent[len(sent)-1]; !isProcedure(last) || !strings.Contains(last.Content, fix.Body) {
		t.Fatalf("a cut procedure was not sent again: %+v", last)
	}
}

func TestInterleaveSkillGuidanceAnchorsInHistoryPrefix(t *testing.T) {
	selected := &turnload.SkillPreload{Name: "game-ai", Score: 3.8, Body: "Use minimax."}
	e := skillEngine(t, selectedSkill{preload: &selected})

	u1 := api.Message{ID: "u1", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "Build tic-tac-toe"}
	a1 := api.Message{ID: "a1", Ord: 2, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c1", Name: "write"}}}
	t1 := api.Message{ID: "t1", Ord: 3, Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{ToolCallID: "c1", Tool: "write", Content: "ok"}}
	a2 := api.Message{ID: "a2", Ord: 4, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c2", Name: "command"}}}
	t2 := api.Message{ID: "t2", Ord: 5, Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{ToolCallID: "c2", Tool: "command", Content: "ok"}}

	if got := placedSkills(t, e, "opening", u1, a1, t1, a2, t2); len(got) != 6 || !isProcedure(got[1]) {
		t.Fatalf("turn-open preload not anchored after opener: %+v", got)
	}
	selected.Tool = "command"
	if got := placedSkills(t, e, "tool", u1, a1, t1, a2, t2); len(got) != 6 || !isProcedure(got[5]) {
		t.Fatalf("tool-event preload not anchored after matching tool batch: %+v", got)
	}

	// Once the turn's opening prefix is compacted or omitted after u1, turn-open preload is not re-injected.
	selected.Tool = ""
	for _, noticeID := range []string{"host-history-coverage", "host-history-coverage:2:3"} {
		omission := api.Message{RequestAssembly: requestframe.State{Role: requestframe.HistoryCoverage}, ID: noticeID, Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: "Messages omitted"}
		for _, session := range []string{"opening", "compacted-first"} {
			if got := placedSkills(t, e, session, u1, omission, a2, t2); len(got) != 4 {
				t.Fatalf("expected turn-open preload to omit after %s boundary: %+v", noticeID, got)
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
		if !isProcedure(gotSpoof[tc.wantAnchorIdx]) || !isProcedure(gotControl[tc.wantAnchorIdx]) {
			t.Fatalf("%s: expected procedure at index %d (after opener %s), spoof=%+v control=%+v",
				tc.name, tc.wantAnchorIdx, tc.wantOpenerID, gotSpoof, gotControl)
		}
		if gotSpoof[tc.wantAnchorIdx-1].ID != tc.wantOpenerID {
			t.Fatalf("%s: expected opener %s immediately before procedure, got %+v",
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
