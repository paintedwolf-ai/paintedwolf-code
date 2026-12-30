package contract

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/registered"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

type fullHeldRegistry struct{}

func (fullHeldRegistry) Run(context.Context, heldcall.Spec, heldcall.Func) (heldcall.Outcome, error) {
	return heldcall.Outcome{}, &heldcall.CapacityError{Limit: 1}
}

func collectBatchDispatchWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	limits := settings.ApplyDerivedSessionLimits(settings.DefaultSessionLimits(), llm.CappedSessionLimits(compaction.DefaultCompactionConfig()))
	limits.MaxToolSpillBytes = limits.MaxToolResultBytes
	reg := tools.NewDefaultRegistry()
	handler := func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return strings.Repeat("x", limits.MaxToolSpillBytes+1), nil
	}
	for _, name := range []string{"read", "git_show"} {
		contractcheck.FailErr(t, "register "+name, reg.Register(name, handler))
	}
	hints, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load refusal guidance", err)
	beforeToolRunCalls := 0
	loop := promptloop.NewPromptLoop(promptloop.PromptLoopDeps{
		Context: promptloop.ContextDeps{
			Tools: reg,
			Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
				return limits, nil
			},
		},
		Tools: promptloop.ToolsDeps{
			HeldCalls: fullHeldRegistry{},
			PolicyCode: func(_ context.Context, _, id string) (policycode.Code, bool) {
				return policycode.Resolve(id)
			},
			BeforeToolRun: func(context.Context, *api.Session, []api.Message, string, map[string]any) (string, bool, error) {
				beforeToolRunCalls++
				return "", false, nil
			},
		},
		Projection: promptloop.ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
		},
		Closeout: promptloop.CloseoutDeps{RejectFmt: guidance.NewStaticRejectFormatter(hints)},
	})
	const pkg = "github.com/lycaon/lycaon/internal/coordinator/promptloop"
	plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surface.SurfaceImplementDispatch}, 1)
	contractcheck.FailErr(t, "compile dispatch plan", err)
	var out refusalWitnesses
	dispatch := func(branch string) []rejectinventory.Source {
		return []rejectinventory.Source{{
			Function: "(*" + pkg + ".toolInvocations).executeToolCall",
			Target:   "(*" + pkg + ".toolInvocations).rejectToolOccurrence",
			Branch:   branch,
		}}
	}
	turn := tools.InvocationTurn{TurnOfferedToolNames: []string{"read"}}
	binding := rejectinventory.MethodIdentity(turn, "BindingDenial")
	out.record(t, "missing provider binding", turn.RejectBinding(tools.ToolMeta{Name: "read"}), policycode.ToolNotOffered.String(), binding,
		rejectinventory.Source{Function: rejectinventory.MethodIdentity(turn, "RejectBinding"), Target: rejectCarrier})
	for _, tc := range []struct {
		tool, code, decision string
		turn                 promptloop.ContractTurn
		surfaceID            string
		sources              []rejectinventory.Source
	}{
		{"read", "TOOL_INVOKE_PROSE_TURN", pkg + ".workerProseAllowsTool", promptloop.ContractTurn{ProseFinish: true}, "", nil},
		// Use an unregistered tool for turnDenial so Tools.Definition would yield
		// TOOL_OWNER_FAILED if turnDenial did not fire; bindingDenial cannot stand in.
		{"unregistered_not_offered", policycode.ToolNotOffered.String(), pkg + ".turnDenialCode", promptloop.ContractTurn{OfferedTools: []string{"command"}}, "", dispatch("if turnDenial")},
		// Offer registered "read" so turnDenialCode returns zero and only bindingDenial fires.
		{"read", policycode.ToolNotOffered.String(), binding, promptloop.ContractTurn{OfferedTools: turn.TurnOfferedToolNames}, "", dispatch("if bindingDenial")},
		{"write", policycode.CoordinatorOrchestrateWriteDenied.String(), pkg + ".turnDenialCode", promptloop.ContractTurn{Plan: plan, OfferedTools: plan.ImmediateNames()}, surface.SurfaceImplementDispatch, nil},
		{"missing", policycode.ToolOwnerFailed.String(), "(github.com/lycaon/lycaon/internal/tools.ToolRegistry).Definition", promptloop.ContractTurn{}, "", nil},
		{"git_show", "HELD_CALL_CAP_REACHED", "errors.As", promptloop.ContractTurn{}, "", nil},
		{"read", policycode.ToolResultTooLarge.String(), "(*" + pkg + ".toolBatch).fitMeasuredToolOutput", promptloop.ContractTurn{}, "", nil},
	} {
		if tc.decision == pkg+".turnDenialCode" && tc.code == policycode.ToolNotOffered.String() {
			if _, registered := reg.Definition(tc.tool); registered {
				t.Fatalf("turnDenial TOOL_NOT_OFFERED witness tool %q must be unregistered so bindingDenial cannot mask it", tc.tool)
			}
		}
		if tc.decision == binding && tc.code == policycode.ToolNotOffered.String() {
			if !slices.Contains(tc.turn.OfferedTools, tc.tool) {
				t.Fatalf("bindingDenial TOOL_NOT_OFFERED witness tool %q must be in OfferedTools so turnDenial cannot mask it", tc.tool)
			}
			if _, registered := reg.Definition(tc.tool); !registered {
				t.Fatalf("bindingDenial TOOL_NOT_OFFERED witness tool %q must be registered", tc.tool)
			}
		}
		beforeCalls := beforeToolRunCalls
		sess := &api.Session{ID: tc.code, AgentType: orchestration.ProfileCoordinator, Posture: api.SessionPostureBuild}
		call := api.ToolCall{ID: "call", Name: tc.tool}
		history, err := loop.ExecuteBatchForContract(t.Context(), sess, api.CoordinatorRunContext{}, nil, tc.surfaceID, tc.turn, []api.ToolCall{call})
		contractcheck.FailErr(t, tc.code, err)
		msg := history[len(history)-1]
		if msg.ToolResult == nil || len(msg.ToolResult.Codes) == 0 || msg.ToolResult.Codes[0] != tc.code {
			t.Fatalf("%s: settled result = %+v", tc.code, msg.ToolResult)
		}
		if tc.decision == binding && tc.code == policycode.ToolNotOffered.String() && beforeToolRunCalls != beforeCalls {
			t.Fatalf("bindingDenial witness for %q bypassed dispatch check and reached BeforeToolRun", tc.tool)
		}
		out = append(out, rejectinventory.Witness{
			Tool: tc.tool, Code: msg.ToolResult.Codes[0], Decision: tc.decision, Sources: tc.sources,
		})
	}
	return out
}

type postureRefusal string

func (code postureRefusal) Evaluate(context.Context, rules.EvalContext) (*rules.RuleOutcome, error) {
	c, _ := registered.Lookup(string(code))
	return &rules.RuleOutcome{Allowed: false, RejectCode: c}, nil
}

func collectPostureRuleWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	codes, err := postureRuleDenyCodes()
	contractcheck.FailErr(t, "load bundled posture denials", err)
	var out []rejectinventory.Witness
	for _, code := range codes {
		engine := toolpolicy.NewEngine(toolpolicy.EngineDeps{Rules: postureRefusal(code)})
		err := engine.EvaluateInvoke(t.Context(), &api.Session{ID: "posture"}, "read", nil)
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code.String() != code {
			t.Fatalf("posture %s: %v", code, err)
		}
		out = append(out, rejectinventory.Witness{Code: reject.Code.String(), Decision: "field github.com/lycaon/lycaon/internal/rules.RuleOutcome.Allowed"})
	}
	return out
}
