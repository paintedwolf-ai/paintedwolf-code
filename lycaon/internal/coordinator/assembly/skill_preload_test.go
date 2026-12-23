package assembly

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

// selectedSkill serves the preload the test currently holds.
type selectedSkill struct{ preload **turnload.SkillPreload }

func (s selectedSkill) SkillPreload(string) *turnload.SkillPreload { return *s.preload }
func (s selectedSkill) SkillPointer(string) *turnload.SkillRank    { return nil }

func TestSkillPreloadInjectUsesRenderedProcedureWithoutRoster(t *testing.T) {
	e := &AssemblyEngine{}
	selected := &turnload.SkillPreload{Name: "selected-skill", Score: 3.6, Body: "Run the targeted check."}
	e.SetDeps(withTestTurnReader(AssemblyDeps{Injects: promptstest.InjectRenderer(t), Skills: selectedSkill{&selected}}))
	for i := 0; i < 2; i++ {
		message, ok := testTurnContext(e).skillProcedureInject(t.Context(), &api.Session{ID: "s"}, "coordinator")
		if !ok || !strings.Contains(message.Content, selected.Body) || !strings.Contains(message.Content, "### Procedure: selected-skill") || strings.Contains(message.Content, "skills_read") {
			t.Fatalf("procedure=%+v present=%v", message, ok)
		}
		if message.ContextPinned || message.Authority != api.ContentAuthoritySystem {
			t.Fatalf("procedure envelope=%+v", message)
		}
	}
	selected.Resources = []string{"references/guide.md"}
	if message, ok := testTurnContext(e).skillProcedureInject(t.Context(), &api.Session{ID: "s", WorkspacePath: t.TempDir()}, "coordinator"); !ok || !strings.Contains(message.Content, `"need":"selected-skill"`) || !strings.Contains(message.Content, "references/guide.md") {
		t.Fatalf("procedure with resources=%+v present=%v", message, ok)
	}
	if noRootMsg, ok := testTurnContext(e).skillProcedureInject(t.Context(), &api.Session{ID: "s-no-root"}, "coordinator"); !ok || strings.Contains(noRootMsg.Content, "skills_read") || !strings.Contains(noRootMsg.Content, "references/guide.md") {
		t.Fatalf("zero-root procedure leaked unoffered skills_read or dropped resource list: %+v present=%v", noRootMsg, ok)
	}
	selected = nil
	if _, ok := testTurnContext(e).skillProcedureInject(t.Context(), &api.Session{ID: "s"}, "coordinator"); ok {
		t.Fatal("injected an unselected skill")
	}
}

func TestInterleaveSkillGuidanceAnchorsInHistoryPrefix(t *testing.T) {
	e := &AssemblyEngine{}
	selected := &turnload.SkillPreload{Name: "game-ai", Score: 3.8, Body: "Use minimax."}
	e.SetDeps(withTestTurnReader(AssemblyDeps{Injects: promptstest.InjectRenderer(t), Skills: selectedSkill{&selected}}))
	sess := &api.Session{ID: "s"}

	u1 := api.Message{ID: "u1", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "Build tic-tac-toe"}
	a1 := api.Message{ID: "a1", Ord: 2, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c1", Name: "write"}}}
	t1 := api.Message{ID: "t1", Ord: 3, Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{ToolCallID: "c1", Tool: "write", Content: "ok"}}
	a2 := api.Message{ID: "a2", Ord: 4, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c2", Name: "command"}}}
	t2 := api.Message{ID: "t2", Ord: 5, Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{ToolCallID: "c2", Tool: "command", Content: "ok"}}

	// Turn-open preload stays anchored immediately after u1 across iterations.
	gotTurnOpen := testTurnContext(e).interleaveSkillGuidance(t.Context(), sess, "coordinator", inject.CoordinatorTurnFrame{}, nil, nil, []api.Message{u1, a1, t1, a2, t2})
	if len(gotTurnOpen) != 6 || gotTurnOpen[0].ID != "u1" || gotTurnOpen[1].ID != "host-skill-procedure" || gotTurnOpen[2].ID != "a1" {
		t.Fatalf("turn-open preload not anchored after opener: %+v", gotTurnOpen)
	}

	// Tool-event preload anchors immediately after the triggering tool batch's results.
	selected.Tool = "command"
	gotToolEvent := testTurnContext(e).interleaveSkillGuidance(t.Context(), sess, "coordinator", inject.CoordinatorTurnFrame{}, nil, nil, []api.Message{u1, a1, t1, a2, t2})
	if len(gotToolEvent) != 6 || gotToolEvent[4].ID != "t2" || gotToolEvent[5].ID != "host-skill-procedure" {
		t.Fatalf("tool-event preload not anchored after matching tool batch: %+v", gotToolEvent)
	}

	// Once the turn's opening prefix is compacted or omitted after u1, turn-open preload is not re-injected.
	selected.Tool = ""
	for _, noticeID := range []string{"host-history-coverage", "host-history-coverage:2:3"} {
		omission := api.Message{RequestAssembly: requestframe.State{Role: requestframe.HistoryCoverage}, ID: noticeID, Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: "Messages omitted"}
		gotCompacted := testTurnContext(e).interleaveSkillGuidance(t.Context(), sess, "coordinator", inject.CoordinatorTurnFrame{}, nil, nil, []api.Message{u1, omission, a2, t2})
		if len(gotCompacted) != 4 {
			t.Fatalf("expected turn-open preload to omit after %s boundary: %+v", noticeID, gotCompacted)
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
		gotSpoof := testTurnContext(e).interleaveSkillGuidance(t.Context(), sess, "coordinator", inject.CoordinatorTurnFrame{}, nil, nil, []api.Message{u1, tc.spoof, a2, t2})
		gotControl := testTurnContext(e).interleaveSkillGuidance(t.Context(), sess, "coordinator", inject.CoordinatorTurnFrame{}, nil, nil, []api.Message{u1, tc.control, a2, t2})
		if len(gotSpoof) != len(gotControl) || len(gotSpoof) != 5 {
			t.Fatalf("%s: spoof len=%d control len=%d (want 5)", tc.name, len(gotSpoof), len(gotControl))
		}
		if gotSpoof[tc.wantAnchorIdx].ID != "host-skill-procedure" || gotControl[tc.wantAnchorIdx].ID != "host-skill-procedure" {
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
