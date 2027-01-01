package contract

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil/guardtest"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// AC-COMPAT-09: over Markdown, each turn rule fires on its trigger through the real
// guards and stock policy. The closeout rules are driven through the real commit path
// in promptloop's TestMarkdownCloseoutRulesFireOnTheirTriggers; the report-phase and
// source-evidence rules through the session's own finish path.
func TestMarkdownTurnRulesFireOnTheirTriggers(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load hints", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	formatter := guidance.NewStaticRejectFormatter(cfg)
	sess := &api.Session{ID: "s1", AgentType: "coordinator", Posture: api.SessionPostureBuild}
	history := []api.Message{{Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Content: surface.HostLoopWakeSentinel}}
	for _, tc := range []struct {
		name, code, content, surfaceID string
		batch                          guard.BatchTurnGuard
	}{
		{name: "directives alone are no answer", code: policycode.CoordinatorCloseoutNoAnswer.String(), content: "[artifact:11111111-1111-1111-1111-111111111111]", surfaceID: spawn.SurfaceImplementSynthesis},
		{name: "bare JSON is no answer", code: policycode.CoordinatorCloseoutNoAnswer.String(), content: `{"synthesis":"Done."}`, surfaceID: spawn.SurfaceImplementSynthesis},
		{name: "a second report in the turn", code: policycode.CoordinatorBatchAlreadyClosed.String(), content: "Second report [read#1:2].", surfaceID: spawn.SurfaceImplementSynthesis, batch: guard.BatchTurnGuard{SynthesisAcceptedThisTurn: true}},
		{name: "an echoed task block", code: policycode.CoordinatorTaskEnvelopeEcho.String(), content: `It returned <task job_id="j1" state="complete"></task>.`, surfaceID: "implement_routing"},
	} {
		t.Run(tc.code+"/"+tc.name, func(t *testing.T) {
			reject, blocked := guardtest.FormatHostNoToolTurnReject(t, sess, history, tc.content, nil, tc.surfaceID, true,
				surface.ImplementSessionState{}, formatter, tc.batch)
			if !blocked || !strings.Contains(reject, "Code: "+tc.code) {
				t.Fatalf("blocked = %v, reject = %q", blocked, reject)
			}
		})
	}

	t.Run(policycode.WaitHiddenText.String()+"/an unpublished update before wait", func(t *testing.T) {
		carrier := api.Message{ID: "c1", Role: api.MessageRoleAssistant, Content: "Waiting on the worker.", ToolCalls: []api.ToolCall{{ID: "w1", Name: "command"}}}
		args := map[string]any{"command": `wait "SELECT id FROM tasks WHERE state = 'done'"`}
		gc := oar.NewGuardContext()
		guard.ObserveWaitVisibility(t.Context(), sess, []api.Message{carrier}, "command", args, true, gc)
		if !gc.Session.UnpublishedToolTextPending {
			t.Fatal("the unpublished update owes nothing")
		}
		quiet := oar.NewGuardContext()
		guard.ObserveWaitVisibility(t.Context(), sess, []api.Message{carrier, {ID: api.MidTurnNoteID("c1"), Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: "Waiting on the worker [task#1]."}}, "command", args, true, quiet)
		if quiet.Session.UnpublishedToolTextPending {
			t.Fatal("a published update still owes")
		}
	})
}
