package promptloop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// A repair reads against the persisted cycle, and an inactive cycle never stitches.
func TestCitationRepairReadsRetainedDraftBeforeGuard(t *testing.T) {
	const pinned = "## Recon report\n\nThe backend manages session lifecycle [missing#1]."
	retained := activeRetained(pinned, 1, false, policycode.SynthHandleNotInLegs.String())
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			CloseoutStallState: func(_ context.Context, sessionID string) guidance.RetainedCloseout {
				if sessionID != "session-1" {
					return guidance.RetainedCloseout{}
				}
				return retained
			},
		},
	})
	assistant := api.Message{ID: "draft-1", Role: api.MessageRoleAssistant, Content: "[cite: c1 => leg-1:list#1]"}
	read, err := loop.Closeout.readCloseoutDraft(t.Context(), &api.Session{ID: "session-1"}, "implement_synthesis", nil, []api.Message{assistant}, assistant)
	testutil.FailErr(t, "read the repair", err)
	if !read.Draft.HasAnswer() || len(read.RepairDefects) > 0 {
		t.Fatalf("read = %+v", read)
	}
	if !strings.HasPrefix(read.Draft.Synthesis, "## Recon report") || !strings.Contains(read.Draft.Synthesis, "[leg-1:list#1]") {
		t.Fatalf("repaired draft = %q", read.Draft.Synthesis)
	}
	if read.Draft.CitedEvidence[0].Evidence != "leg-1:list#1" {
		t.Fatalf("metadata = %+v", read.Draft.CitedEvidence)
	}
	inactive, err := loop.Closeout.readCloseoutDraft(t.Context(), &api.Session{ID: "other"}, "implement_synthesis", nil, []api.Message{assistant}, assistant)
	testutil.FailErr(t, "read an inactive repair", err)
	if inactive.Draft.HasAnswer() || len(inactive.RepairDefects) != 1 {
		t.Fatalf("an inactive cycle recovered a retired report: %+v", inactive)
	}
	worker, err := loop.Closeout.readCloseoutDraft(t.Context(), &api.Session{ID: "session-1", ParentSessionID: "p"}, "implement_synthesis", nil, nil, assistant)
	testutil.FailErr(t, "read a worker turn", err)
	if worker.Draft.HasAnswer() {
		t.Fatalf("a worker turn is no closeout: %+v", worker)
	}
	routing, err := loop.Closeout.readCloseoutDraft(t.Context(), &api.Session{ID: "session-1"}, "implement_routing", nil, nil, assistant)
	testutil.FailErr(t, "read a routing turn", err)
	if routing.Draft.HasAnswer() {
		t.Fatalf("a routing turn is no closeout: %+v", routing)
	}
}

func TestCloseoutToolRecoveryRetiresBeforeEveryOutcome(t *testing.T) {
	for _, outcome := range []string{"completed", "failed", "rejected", "blocked", "checkpoint failure"} {
		t.Run(outcome, func(t *testing.T) {
			retained := guidance.RetainedCloseout{Active: true, Attempt: 2, DocumentAttempt: 1, Draft: markdownRead("stale success", false).Draft, ForcedBy: []string{"citation"}}
			reg := toolstest.NewRegistry()
			executed := 0
			defer func() {
				want := 0
				if outcome == "completed" || outcome == "failed" {
					want = 7
				}
				if executed != want {
					t.Fatalf("handler executions=%d, want %d", executed, want)
				}
			}()
			_ = reg.Register("write", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				executed++
				if retained.Active {
					t.Fatal("tool ran before pinned report retired")
				}
				if outcome == "failed" {
					return "", errors.New("write failed")
				}
				return "current observation", nil
			})
			loop := NewPromptLoopForTest(PromptLoopDeps{Context: ContextDeps{Tools: reg}, Closeout: CloseoutDeps{
				CloseoutStallState: func(context.Context, string) guidance.RetainedCloseout { return retained },
				CloseoutTrackingDeps: CloseoutTrackingDeps{
					ResumeCloseoutWork: func(context.Context, string) {
						retained = guidance.RetainedCloseout{Attempt: retained.Attempt, DocumentAttempt: retained.DocumentAttempt}
					},
				},
				AssembleLedgerCloseout: func(context.Context, string, string, []string, guidance.CloseoutDraft, int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
					t.Fatal("tool recovery assembled an old conclusion")
					return guidance.CoordinatorCompletionReport{}, nil
				},
			}, Tools: ToolsDeps{PolicyCode: stockPolicyCode, BeforeToolRun: func(context.Context, *api.Session, []api.Message, string, map[string]any) (string, bool, error) {
				if retained.Active {
					t.Fatal("admission saw active pin")
				}
				if outcome == "rejected" || outcome == "blocked" {
					return "", false, guidance.NewRefusal(policycodetest.Declare(t, "COMMAND_REPEAT_FAILURE"), "failed prior observation")
				}
				return "", false, nil
			}}, Projection: ProjectionDeps{AppendMessages: func(context.Context, string, ...api.Message) error { return nil }, CheckpointTurn: func(context.Context, string, string, store.TurnPhase, string) error {
				if retained.Active {
					t.Fatal("checkpoint saw active pin")
				}
				if outcome == "checkpoint failure" {
					return errors.New("checkpoint failed")
				}
				return nil
			}}})
			st := &promptLoopTurnState{
				turnBatchState:    turnBatchState{turnToolPlan: toolsurface.Compile([]string{"write"}, nil)},
				turnID:            "turn",
				attemptID:         "attempt",
				turnCloseoutState: turnCloseoutState{closeoutRetry: closeoutRetryState{attempt: 2, documentAttempt: 1, prevKey: "old", codes: []string{"citation"}}},
			}
			st.stampOfferedToolNames([]tools.ToolMeta{{Name: "write"}})
			st.reader = testCoordinatorReader(t, st.offeredToolNames...)
			sess := &api.Session{ID: "session"}
			for i := 0; i < 7; i++ {
				call := api.ToolCall{ID: fmt.Sprint(i), Name: "write", Args: map[string]any{"path": "missing"}}
				msg := api.Message{ID: fmt.Sprint("assistant", i), Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{call}}
				st.history = append(st.history, msg)
				result, err := loop.processPromptLoopAssistantTurn(t.Context(), sess, sess.ID, PromptRunInput{}, i, 20, "implement_investigate", "inspect", st, msg, &modelcall.Completion{ToolCalls: msg.ToolCalls})
				if outcome == "checkpoint failure" {
					if err == nil {
						t.Fatal("expected checkpoint failure")
					}
				} else {
					testutil.FailErr(t, "process recovery attempt", err)
				}
				if retained.Active || retained.Draft.Synthesis != "" || st.closeoutRetry.attempt != 2 || st.closeoutRetry.documentAttempt != 1 || st.closeoutRetry.prevKey != "" || len(st.closeoutRetry.codes) != 0 {
					t.Fatalf("retirement lost invariant: %+v / %+v", retained, st.closeoutRetry)
				}
				if result.exit == loopExitCompleted {
					t.Fatal("tool recovery accepted stale report")
				}
				if result.breakLoop {
					if outcome == "blocked" || outcome == "rejected" {
						if result.exit != loopExitBlockedLoop {
							t.Fatalf("repeated refusal exit = %v", result.exit)
						}
						return
					}
					break
				}
			}
			if outcome == "blocked" {
				t.Fatal("repeated rejected recovery did not stop")
			}
			fresh := "Fresh conclusion: the file is still missing."
			read, err := loop.Closeout.readCloseoutDraft(t.Context(), sess, "implement_investigate", nil, nil, api.Message{Content: fresh})
			testutil.FailErr(t, "read the fresh report", err)
			if read.Draft.Synthesis != fresh || len(read.RepairDefects) > 0 {
				t.Fatalf("fresh report overwritten: %+v", read)
			}
		})
	}
}

// Citation and report-document repairs offer resuming work exactly when the repair
// turn can call the closed turn's tools, and select the matching repair kick for the transition.
func TestCloseoutRecoveryCopyUsesCallableTools(t *testing.T) {
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	reg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	release := anchor.SetAnchorsFor(func(context.Context, string) *anchor.Registry { return reg })
	defer release()

	for _, repair := range []struct {
		code       policycode.Code
		wantKickID string
	}{
		{code: policycode.InvestHandleNotObserved, wantKickID: anchor.InformRenderFor(t.Context(), anchor.CoordinatorCitationGrounding, anchor.MatchContext{Surface: "coordinator", SessionID: "session"})},
		{code: policycode.ReportFenceUnreadable, wantKickID: anchor.InformRenderFor(t.Context(), anchor.CoordinatorReportDocument, anchor.MatchContext{Surface: "coordinator", SessionID: "session"})},
	} {
		for _, tc := range []struct {
			name          string
			offered       []string
			prose         bool
			wantResume    bool
			priorDocument bool
		}{
			{name: "callable", offered: []string{"read", "request_tools"}, wantResume: true},
			{name: "unstamped"},
			{name: "empty", offered: []string{}},
			{name: "prose_only", offered: []string{"read", "skills_read"}, prose: true, wantResume: false},
			{name: "after_document_repair", offered: []string{"read", "skills_read"}, priorDocument: true, wantResume: true},
		} {
			t.Run(repair.code.String()+"/"+tc.name, func(t *testing.T) {
				engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
				var rendered, gotKickID string
				var gotData map[string]any
				loop := NewPromptLoopForTest(PromptLoopDeps{Projection: ProjectionDeps{AppendMessages: func(context.Context, string, ...api.Message) error { return nil }}, Closeout: CloseoutDeps{
					HintConfig: loadCoordinatorTestHintConfig(t),
					CloseoutStallState: func(context.Context, string) guidance.RetainedCloseout {
						if tc.priorDocument {
							return guidance.RetainedCloseout{Active: true, ForcedBy: []string{policycode.ReportDocumentInvalid.String()}}
						}
						return guidance.RetainedCloseout{}
					},
					CloseoutTrackingDeps: CloseoutTrackingDeps{
						RenderRepairKick: func(ctx context.Context, reader prompts.Reader, id string, data map[string]any) (string, error) {
							gotKickID = id
							gotData = data
							var err error
							rendered, err = engine.RenderRepairKick(ctx, reader, id, data)
							return rendered, err
						},
					},
				}})
				st := &promptLoopTurnState{proseFinish: tc.prose, turnStreamState: turnStreamState{offeredToolNames: tc.offered}}
				st.reader = testCoordinatorReader(t, st.offeredToolNames...)
				out, err := loop.Closeout.rejectCloseoutGrounding(t.Context(), "session", st, nil, "", &oar.Decision{Code: repair.code, Copy: map[string]string{"what": "Closeout refused"}}, markdownRead("Pinned report", false).Draft, nil)
				testutil.FailErr(t, "render closeout rejection", err)
				if strings.TrimSpace(rendered) == "" {
					t.Fatal("rendered repair kick must be non-empty")
				}
				if gotKickID != repair.wantKickID {
					t.Fatalf("kick id = %q, want %q", gotKickID, repair.wantKickID)
				}
				if got, _ := gotData["resume_work_allowed"].(bool); got != tc.wantResume {
					t.Fatalf("resume_work_allowed = %v, want %v (data=%+v)", got, tc.wantResume, gotData)
				}
				if !out.retry {
					t.Fatalf("expected closeout rejection to transition into retry, got %+v", out)
				}
			})
		}
	}
}

func TestCloseoutAsyncRetirementClearsLocalOffenderBeforeFreshReport(t *testing.T) {
	const fresh = "Fresh report after worker failed."
	stopped := errors.New("inspection boundary")
	st := &promptLoopTurnState{turnCloseoutState: turnCloseoutState{closeoutRetry: closeoutRetryState{attempt: 2, documentAttempt: 1, prevKey: "old offender", codes: []string{"old refusal"}}}}
	st.reader = testCoordinatorReader(t, st.offeredToolNames...)
	loop := NewPromptLoopForTest(PromptLoopDeps{Closeout: CloseoutDeps{
		CloseoutStallState: func(context.Context, string) guidance.RetainedCloseout {
			return guidance.RetainedCloseout{Attempt: 2, DocumentAttempt: 1}
		},
		EvaluateCloseoutBlock: func(context.Context, *api.Session, *oar.GuardContext) (*oar.Decision, error) {
			if st.closeoutRetry.prevKey != "" || len(st.closeoutRetry.codes) != 0 || st.closeoutRetry.attempt != 2 || st.closeoutRetry.documentAttempt != 1 {
				t.Fatalf("stale local repair state: %+v", st.closeoutRetry)
			}
			return nil, stopped
		},
	}})
	_, err := loop.Closeout.handleAcceptedCloseoutReport(t.Context(), &api.Session{ID: "session"}, "session", "implement_investigate", st, nil, api.Message{}, markdownRead(fresh, false))
	if !errors.Is(err, stopped) {
		t.Fatalf("fresh report didn't reach observation boundary: %v", err)
	}
}

func TestRetainedAnswerSurvivesObservingToolsOnly(t *testing.T) {
	const assistant = "assistant-1"
	read := `{"state":"completed","status":0,"stdout":"package x","completed_effects":0,"uncertain_effects":0}`
	wrote := `{"state":"completed","status":0,"completed_effects":1,"uncertain_effects":0}`
	maybe := `{"state":"completed","status":0,"completed_effects":0,"uncertain_effects":1}`
	running := `{"state":"running","completed_effects":0,"uncertain_effects":0}`
	for _, tc := range []struct {
		name    string
		calls   []string
		results map[string]string
		refused bool
		keeps   bool
	}{
		{"read-only tool", []string{"read"}, nil, false, true},
		{"skills_read", []string{"skills_read"}, nil, false, true},
		{"bookkeeping", []string{"update_progress"}, nil, false, true},
		{"read-only command", []string{"command"}, map[string]string{"command": read}, false, true},
		{"command with effects", []string{"command"}, map[string]string{"command": wrote}, false, false},
		{"command with uncertain effects", []string{"command"}, map[string]string{"command": maybe}, false, false},
		{"command still running", []string{"command"}, map[string]string{"command": running}, false, false},
		{"command with unreadable outcome", []string{"command"}, map[string]string{"command": "refused"}, false, false},
		{"command with no outcome", []string{"command"}, nil, false, false},
		{"command the host refused", []string{"command"}, map[string]string{"command": "refused"}, true, true},
		{"write", []string{"write"}, nil, false, false},
		{"observer beside a write", []string{"skills_read", "write"}, nil, false, false},
		{"unknown tool", []string{"no_such_tool"}, nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := toolstest.NewRegistry()
			for _, name := range []string{"skills_read", "command"} {
				_ = reg.Register(name, func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil })
			}
			retained := guidance.RetainedCloseout{Active: true}
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Context:  ContextDeps{Tools: reg},
				Closeout: CloseoutDeps{CloseoutTrackingDeps: CloseoutTrackingDeps{ResumeCloseoutWork: func(context.Context, string) { retained.Active = false }}},
			})
			var calls []api.ToolCall
			var history []api.Message
			for _, name := range tc.calls {
				calls = append(calls, api.ToolCall{ID: name + "-1", Name: name})
				if output, ok := tc.results[name]; ok {
					result := &api.ToolResult{Tool: name, ToolCallID: name + "-1", AssistantMessageID: assistant, Content: output}
					if tc.refused {
						result.Invocation = &api.InvocationReceipt{Status: api.InvocationStatusRejected, Invoked: new(bool)}
					}
					history = append(history, api.Message{Role: api.MessageRoleTool, ToolResult: result})
				}
			}
			st := &promptLoopTurnState{}
			loop.Closeout.retireBeforeEffects(t.Context(), "s", st, calls)
			loop.Closeout.retireAfterCommands(t.Context(), "s", st, calls, history, assistant)
			if retained.Active != tc.keeps {
				t.Fatalf("retained after batch = %t, want %t", retained.Active, tc.keeps)
			}
		})
	}
}
