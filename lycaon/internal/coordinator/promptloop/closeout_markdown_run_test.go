package promptloop_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonshape"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/vocabulary"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

type markdownRunLedger struct{ ledger evidence.Ledger }

func (r markdownRunLedger) LoadLedger(context.Context, string) (evidence.Ledger, error) {
	return r.ledger, nil
}

func (markdownRunLedger) WorkerLegs(context.Context, string, time.Time) ([]guidance.EvidenceLeg, error) {
	return nil, nil
}

func (markdownRunLedger) WatchMatches(context.Context, string, time.Time) ([]string, error) {
	return nil, nil
}

type markdownRun struct {
	store    *store.Repositories
	session  *api.Session
	deps     promptloop.PromptLoopDeps
	outputs  []string
	versions []string
	retained guidance.RetainedCloseout
}

// The fixture redacts stored output against a fixed evidence ledger.
func newMarkdownRun(t *testing.T, completions ...*modelcall.Completion) *markdownRun {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	r := &markdownRun{store: storetest.New(t, "project")}
	session, err := r.store.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "project")
	testutil.FailErr(t, "create session", err)
	r.session = session
	testdbseed.InsertSessionWorkflowRun(t, r.store.DB(), "run-1", session.ID, "running")
	deps := promptloop.StoreDeps(r.store)
	deps.Projection.AppendMessages = func(ctx context.Context, sessionID string, messages ...api.Message) error {
		for i := range messages {
			messages[i].WorkflowRunID = "run-1"
		}
		return r.store.Transcript.AppendMessages(ctx, sessionID, messages...)
	}
	deps.Model.LLM = &sequentialLLMClient{completions: completions}
	deps.Context.Tools = toolstest.NewRegistry()
	deps.Context.Policy = &recordingToolPolicy{}
	deps.Context.CoordinatorFrame = staticCoordinatorContext{run: api.CoordinatorRunContext{RunID: "run-1", WorkflowID: "reporttest", CurrentPhase: "report"}}
	deps.Projection.RedactMessageForStorage = func(_ context.Context, msg api.Message) (api.Message, bool) {
		if !strings.Contains(msg.Content, "s3cret") {
			return msg, false
		}
		msg.Content = strings.ReplaceAll(msg.Content, "s3cret", "[REDACTED VALUE]")
		return msg, true
	}
	deps.Projection.SettleModelOutput = func(ctx context.Context, out store.ModelOutput) (store.ModelOutput, error) {
		r.outputs = append(r.outputs, out.Content)
		return r.store.Turns.SettleModelOutput(ctx, out)
	}
	deps.Projection.AppendDraftVersion = func(ctx context.Context, sessionID, messageID, body, code string) (int, error) {
		r.versions = append(r.versions, body)
		return r.store.Transcript.AppendDraftVersion(ctx, sessionID, messageID, body, code)
	}
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hints", err)
	deps.Closeout.HintConfig = hints
	deps.Closeout.RejectFmt = guidance.NewStaticRejectFormatter(hints)
	deps.Closeout.EvidenceLedger = markdownRunLedger{ledger: evidence.AssembleLedger([]evidence.Record{{
		Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "a.go",
		Body: []string{"1|one", "2|two", "3|three"}, LineRanges: []evidence.LineRange{{Start: 1, End: 3}},
	}})}
	deps.Closeout.CitationRoots = func(context.Context, *api.Session) evidence.CitationRoots { return evidence.CitationRoots{} }
	deps.Closeout.EvaluateCloseoutBlock = func(_ context.Context, _ *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
		if gc.Rejection.RejectObservation == guidance.PresentationObservation(policycode.PresentImageUnobserved.String()) {
			return &oar.Decision{Code: policycode.PresentImageUnobserved, Effect: oarcore.EffectBlock, Data: gc.RejectData[policycode.PresentImageUnobserved.String()]}, nil
		}
		if len(gc.Grounding.UnobservedCitedHandles) == 0 {
			return nil, nil
		}
		return &oar.Decision{Code: policycode.SynthHandleNotInLegs, Effect: oarcore.EffectBlock, Data: gc.RejectData[policycode.SynthHandleNotInLegs.String()]}, nil
	}
	deps.Closeout.CloseoutStallState = func(context.Context, string) guidance.RetainedCloseout { return r.retained }
	deps.Closeout.NoteCloseoutGroundingReject = func(_ context.Context, _, code, key string, draft guidance.CloseoutDraft, unread []jsonshape.Issue) (int, string) {
		r.retained.Active = true
		r.retained.Attempt++
		r.retained.PrevKey = key
		r.retained.ForcedBy = append(r.retained.ForcedBy, code)
		r.retained.Unread = unread
		r.retained.Retain(draft)
		r.retained.BodyRepair = guidance.PresentationObservation(code) != ""
		return r.retained.Attempt, ""
	}
	deps.Closeout.ClearCloseoutStall = func(context.Context, string) { r.retained = guidance.RetainedCloseout{} }
	r.deps = deps
	return r
}

func (r *markdownRun) run(t *testing.T, history []api.Message) (*promptloop.PromptRunResult, api.Message) {
	t.Helper()
	ctx := t.Context()
	execution, err := r.store.Turns.BeginTurn(ctx, store.TurnStart{SessionID: r.session.ID, ProjectID: r.session.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}"})
	testutil.FailErr(t, "begin turn", err)
	result, err := promptloop.NewPromptLoopForTest(r.deps).Run(ctx, promptloop.PromptRunInput{
		SessionID: r.session.ID, Session: r.session, TurnID: execution.Turn.ID, AttemptID: execution.Attempt.ID,
		History: history, ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: r.session.ID}},
	})
	testutil.FailErr(t, "run the turn", err)
	stored, err := r.store.Transcript.GetMessages(ctx, r.session.ID)
	testutil.FailErr(t, "read messages", err)
	for _, message := range stored {
		if message.ID == result.LastAssistantID {
			return result, message
		}
	}
	t.Fatalf("no committed row %q in %+v", result.LastAssistantID, stored)
	return nil, api.Message{}
}

func reportTopology(t *testing.T, message api.Message) bool {
	t.Helper()
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "reporttest", Version: "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "report", CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"topology_report_delivered"}, Next: "done"},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	return workflow.ReportPhaseCompletion(message, &api.WorkflowRun{ID: "run-1", CurrentPhase: "report", Status: api.WorkflowRunStatusRunning}, manifest)
}

func citedHistory() []api.Message {
	return []api.Message{
		{ID: "user", Role: api.MessageRoleUser, Content: "Inspect it."},
		{ID: "call", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "r1", Name: "read"}}},
		{ID: "result", Role: api.MessageRoleTool, EvidenceHandles: []string{"read#1"}, ToolResult: &api.ToolResult{ToolCallID: "r1", Tool: "read", Outcome: api.ToolResultOutcomeCompleted}},
	}
}

func TestMarkdownRunCommitsDeliverableReport(t *testing.T) {
	r := newMarkdownRun(t, &modelcall.Completion{Content: "The cause is here [read#1:2].\n[verify: targeted - Ran it]"})
	_, message := r.run(t, citedHistory())
	if message.Content != "The cause is here [a.go:2](a.go#L2)." {
		t.Fatalf("display = %q", message.Content)
	}
	if message.Grounding == nil || !message.Grounding.Traced || message.Grounding.Verification == nil {
		t.Fatalf("grounding = %+v", message.Grounding)
	}
	if !reportTopology(t, message) {
		t.Fatalf("topology_report_delivered unmet by %+v", message)
	}
}

func TestMarkdownRunPublishesEvidenceOptionalReplyWithoutReporting(t *testing.T) {
	r := newMarkdownRun(t, &modelcall.Completion{Content: "You're welcome."})
	_, message := r.run(t, []api.Message{{ID: "user", Role: api.MessageRoleUser, Content: "Thanks."}})
	g := message.Grounding
	if g == nil || !g.EvidenceOptional || !g.Traced || g.HostAssembled {
		t.Fatalf("grounding = %+v", g)
	}
	if message.Kind != api.MessageKindCompletionReport || reportTopology(t, message) {
		t.Fatalf("message = %+v", message)
	}
}

// Citation offsets refer to the screened model output, before presentation.
func TestModelOutputsKeepScreenedModelTextAndMessagesHoldPresentation(t *testing.T) {
	const raw = "The key s3cret lives here [read#1:2].\n[verify: inspection - Read it]\n\n```\n[read#1:3]\n```"
	const screened = "The key [REDACTED VALUE] lives here [read#1:2].\n[verify: inspection - Read it]\n\n```\n[read#1:3]\n```"
	r := newMarkdownRun(t, &modelcall.Completion{Content: raw})
	_, message := r.run(t, citedHistory())
	if len(r.outputs) != 1 || r.outputs[0] != screened {
		t.Fatalf("model_outputs.content = %q, want the screened model text", r.outputs)
	}
	const presented = "The key [REDACTED VALUE] lives here [a.go:2](a.go#L2).\n\n```\n[read#1:3]\n```"
	if message.Content != presented {
		t.Fatalf("messages.content = %q, want %q", message.Content, presented)
	}
}

// Training retains both responses while the repair preserves the original narrative.
func TestMarkdownRunRepairsByOccurrence(t *testing.T) {
	r := newMarkdownRun(t,
		&modelcall.Completion{Content: "The cause is here [read#9:2]."},
		&modelcall.Completion{Content: "[cite: c1 => read#1:2]"},
	)
	_, message := r.run(t, citedHistory())
	if message.Content != "The cause is here [a.go:2](a.go#L2)." {
		t.Fatalf("display = %q", message.Content)
	}
	if message.Grounding == nil || !message.Grounding.Traced || message.Grounding.HostAssembled {
		t.Fatalf("grounding = %+v", message.Grounding)
	}
	if len(r.outputs) != 2 || r.outputs[0] != "The cause is here [read#9:2]." || r.outputs[1] != "[cite: c1 => read#1:2]" {
		t.Fatalf("model outputs = %q", r.outputs)
	}
	if len(r.versions) != 1 || r.versions[0] != "The cause is here [read#9:2]." {
		t.Fatalf("rejected draft versions = %q", r.versions)
	}
	if !reportTopology(t, message) {
		t.Fatalf("topology_report_delivered unmet by %+v", message)
	}
}

func TestMarkdownRunNeverAcceptsBareJSON(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"report envelope", `{"synthesis":"All done.","cited_evidence":[{"evidence":"read#1"}]}`},
		{"retired tool call", `{"name":"surface_note","arguments":{"summary":"All done."}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newMarkdownRun(t, &modelcall.Completion{Content: tc.content})
			_, message := r.run(t, citedHistory())
			if message.Kind == api.MessageKindCompletionReport || message.Grounding != nil || reportTopology(t, message) {
				t.Fatalf("bare JSON accepted: %+v", message)
			}
		})
	}
}

type recordedReplay struct {
	promptloopStreamStub
	content string
	tokens  []string
}

func (r *recordedReplay) CacheReplay(_, content string, tokens []string) {
	r.content, r.tokens = content, tokens
}

type promptloopStreamStub struct{}

func (promptloopStreamStub) CacheComposing(string, string, int) {}

func (promptloopStreamStub) CacheLive(string, string, string, []string, int) {}
func (promptloopStreamStub) Project(context.Context, string, api.Message) error {
	return nil
}
func (promptloopStreamStub) Finish(context.Context, string) {}

// Replay must use the persisted presentation.
func TestReplayCacheHoldsNoRawCitationNodes(t *testing.T) {
	r := newMarkdownRun(t, &modelcall.Completion{Content: "The cause is here [read#1:2]."})
	replay := &recordedReplay{}
	r.deps.Projection.Streams = replay
	_, message := r.run(t, citedHistory())
	if replay.content != "" || len(replay.tokens) != 0 {
		t.Fatalf("replay cache = %q %v", replay.content, replay.tokens)
	}
	if strings.Contains(message.Content, "[read#1") {
		t.Fatalf("accepted row = %q", message.Content)
	}
}

func TestMarkdownRunRepairsAnUnobservedImageByReplacingTheBody(t *testing.T) {
	r := newMarkdownRun(t,
		&modelcall.Completion{Content: "The cause is here [read#1:2].\n\n![capture](https://placeholder.example/648x440?text=Capture)"},
		&modelcall.Completion{Content: "The cause is on the second line [read#1:2]."},
	)
	_, message := r.run(t, citedHistory())
	if message.Content != "The cause is on the second line [a.go:2](a.go#L2)." {
		t.Fatalf("display = %q", message.Content)
	}
	if message.Grounding == nil || !message.Grounding.Traced || message.Grounding.HostAssembled {
		t.Fatalf("grounding = %+v", message.Grounding)
	}
}

func TestFinalTurnRefusalStillDeliversTheAnswer(t *testing.T) {
	const statement = "The limiter reads left outside its lock"
	for _, tc := range []struct {
		name, response string
		code           string
		present        string
	}{
		{"invalid citation", statement + " [read#99:2].", policycode.SynthHandleNotInLegs.String(), statement + "."},
		{"unverifiable range", statement + " [a.go:2-9].", policycode.SynthCitationUnverifiable.String(), statement + "."},
		{"presentation refusal", statement + " [read#1:2].\n\n![chart](https://example.test/unseen.png)", policycode.PresentImageUnobserved.String(), statement},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newMarkdownRun(t, &modelcall.Completion{Content: tc.response})
			r.deps.Context.Limits = loopTestLimits(1)
			var ledger = r.deps.Closeout.EvidenceLedger.(markdownRunLedger).ledger
			r.deps.Closeout.AssembleLedgerCloseout = func(_ context.Context, _, surface string, codes []string, draft guidance.CloseoutDraft, retries int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
				return guidance.AssembleRetainedCloseout(evidence.CitationRoots{}, surface, guidance.CloseoutEvidence{Ledger: ledger}, draft, nil, codes[len(codes)-1], retries)
			}
			evaluate := r.deps.Closeout.EvaluateCloseoutBlock
			r.deps.Closeout.EvaluateCloseoutBlock = func(ctx context.Context, sess *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
				if gc.Grounding.CitationUnverifiable {
					return &oar.Decision{Code: policycode.SynthCitationUnverifiable, Effect: oarcore.EffectBlock, Data: gc.RejectData[policycode.SynthCitationUnverifiable.String()]}, nil
				}
				return evaluate(ctx, sess, gc)
			}
			result, message := r.run(t, []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Is the limiter safe?"}})
			if !strings.Contains(result.LastAssistantContent, tc.present) {
				t.Fatalf("delivered %q, want it to hold %q", result.LastAssistantContent, tc.present)
			}
			if message.Kind != api.MessageKindCompletionReport || message.Grounding == nil || !message.Grounding.HostAssembled || message.Grounding.Traced || message.Grounding.HintCode != tc.code {
				t.Fatalf("metadata is not honest about assembly: kind=%s grounding=%+v", message.Kind, message.Grounding)
			}
		})
	}
}

func TestRefusalWithATurnLeftStillRepairs(t *testing.T) {
	r := newMarkdownRun(t, &modelcall.Completion{Content: "It holds [read#99:2]."}, &modelcall.Completion{Content: "[cite: c1 => read#1:2]"})
	r.deps.Context.Limits = loopTestLimits(2)
	result, message := r.run(t, []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Does it hold?"}})
	if message.Grounding == nil || message.Grounding.HostAssembled || !strings.Contains(result.LastAssistantContent, "a.go:2") {
		t.Fatalf("repair turn did not land: %q grounding=%+v", result.LastAssistantContent, message.Grounding)
	}
}

func (r *markdownRun) withAssembler() {
	ledger := r.deps.Closeout.EvidenceLedger.(markdownRunLedger).ledger
	r.deps.Closeout.AssembleLedgerCloseout = func(_ context.Context, _, surface string, codes []string, draft guidance.CloseoutDraft, retries int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
		return guidance.AssembleRetainedCloseout(evidence.CitationRoots{}, surface, guidance.CloseoutEvidence{Ledger: ledger}, draft, nil, codes[len(codes)-1], retries)
	}
}

func TestFinalTurnWithNoAnswerStillEndsWithSomething(t *testing.T) {
	toolOnly := &modelcall.Completion{ToolCalls: []api.ToolCall{{ID: "c1", Name: "read", Args: map[string]any{"path": "a.go"}}}}
	for _, tc := range []struct {
		name           string
		completions    []*modelcall.Completion
		limit          int
		retainedAnswer string
	}{
		{"a tool call and nothing else", []*modelcall.Completion{toolOnly}, 1, ""},
		{"an empty reply", []*modelcall.Completion{{}}, 1, ""},
		{"a refused answer, then a tool call", []*modelcall.Completion{{Content: "The limiter races [read#99:2]."}, toolOnly}, 2, "The limiter races"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newMarkdownRun(t, tc.completions...)
			r.withAssembler()
			client := r.deps.Model.LLM.(*sequentialLLMClient)
			r.deps.Context.BuildMessages = func(_ context.Context, _ *api.Session, history []api.Message, frame *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				if len(client.requests)+1 == tc.limit {
					frame.RunContext.PhaseCoordinatorSurface = surface.SurfaceImplementDispatch
				}
				return history, nil
			}
			var closingSurface string
			assemble := r.deps.Closeout.AssembleLedgerCloseout
			r.deps.Closeout.AssembleLedgerCloseout = func(ctx context.Context, id, compiled string, codes []string, draft guidance.CloseoutDraft, retries int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
				closingSurface = compiled
				return assemble(ctx, id, compiled, codes, draft, retries)
			}
			r.deps.Context.Limits = loopTestLimits(tc.limit)
			result, message := r.run(t, []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Is it safe?"}})
			if len(client.requests) != tc.limit || client.requests[tc.limit-1].Debug.Surface != surface.SurfaceImplementDispatch {
				t.Fatalf("expected %d requests ending in %s, got %d requests", tc.limit, surface.SurfaceImplementDispatch, len(client.requests))
			}
			if tc.limit > 1 && (!surface.SurfaceDeliversReport(client.requests[0].Debug.Surface) || client.requests[0].Debug.Surface == closingSurface) {
				t.Fatalf("expected report repair before surface change, got %q then %q", client.requests[0].Debug.Surface, closingSurface)
			}
			if closingSurface != surface.SurfaceImplementDispatch {
				t.Fatalf("host closing received surface %q, want %s", closingSurface, surface.SurfaceImplementDispatch)
			}
			if strings.TrimSpace(result.LastAssistantContent) == "" || (tc.retainedAnswer != "" && !strings.Contains(result.LastAssistantContent, tc.retainedAnswer)) {
				t.Fatalf("delivered %q, expected retained answer %q", result.LastAssistantContent, tc.retainedAnswer)
			}
			if message.Grounding == nil || !message.Grounding.HostAssembled || message.Grounding.Traced || message.Grounding.HintCode != policycode.CoordinatorCloseoutNoAnswer.String() {
				t.Fatalf("not marked host assembled: %+v", message.Grounding)
			}
		})
	}
}

// An unnumbered record supports a bare handle but cannot prove a line number.
func TestWorkerCoordinateRepairsToTheOfferedBareHandle(t *testing.T) {
	reg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	defer anchor.SetAnchorsFor(func(context.Context, string) *anchor.Registry { return reg })()
	body := make([]string, 0, 31)
	for line := 1; line <= 31; line++ {
		body = append(body, fmt.Sprintf("line %d of the file", line))
	}
	worker := evidence.NamespaceLedger(evidence.AssembleLedger([]evidence.Record{
		{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, SourceTool: "command", Path: "main.go", Body: []string{"line 13 of the file"}, LineRanges: []evidence.LineRange{{Start: 13, End: 13}},
			SourceDelivery: &evidence.SourceDelivery{ResponseID: "r", DeliveryID: "d1", StartLine: 13, EndLine: 13, LineNumbered: true}},
		{Handle: "read#2", Kind: "read", Shape: evidence.ShapeFileRegion, SourceTool: "command", Path: "main.go", Body: body, LineRanges: []evidence.LineRange{{Start: 1, End: 31}},
			SourceDelivery: &evidence.SourceDelivery{ResponseID: "r", DeliveryID: "d2", StartLine: 1, EndLine: 31}},
	}), "leg-a")
	r := newMarkdownRun(t, &modelcall.Completion{Content: "The handler is wrong [leg-a:read#1:14]."}, &modelcall.Completion{Content: "[cite: c1 => leg-a:read#2]"})
	r.deps.Closeout.EvidenceLedger = markdownRunLedger{ledger: worker}
	r.deps.Context.Limits = loopTestLimits(4)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	var kick string
	r.deps.Closeout.RenderRepairKick = func(ctx context.Context, reader prompts.Reader, id string, data map[string]any) (string, error) {
		rendered, err := engine.RenderRepairKick(ctx, reader, id, data)
		kick = rendered
		return rendered, err
	}
	evaluate := r.deps.Closeout.EvaluateCloseoutBlock
	r.deps.Closeout.EvaluateCloseoutBlock = func(ctx context.Context, sess *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
		if gc.Grounding.CitationUnverifiable {
			return &oar.Decision{Code: policycode.SynthCitationUnverifiable, Effect: oarcore.EffectBlock, Data: gc.RejectData[policycode.SynthCitationUnverifiable.String()]}, nil
		}
		return evaluate(ctx, sess, gc)
	}
	result, message := r.run(t, []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Inspect it."}})
	for _, want := range []string{"[cite: c1 => leg-a:read#2]", "cannot re-read"} {
		if !strings.Contains(kick, want) {
			t.Fatalf("kick lacks %q:\n%s", want, kick)
		}
	}
	if message.Grounding == nil || message.Grounding.HostAssembled || !strings.Contains(result.LastAssistantContent, "main.go") {
		t.Fatalf("repair did not land: %q grounding=%+v", result.LastAssistantContent, message.Grounding)
	}
}

// This provider refuses tool history without matching definitions.
type refusingFinalTurnClient struct {
	sequentialLLMClient
	refusal error
}

func (c *refusingFinalTurnClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	if req.ToolUse == modelcall.ToolUseForbidden {
		return nil, c.refusal
	}
	return c.sequentialLLMClient.Stream(ctx, req)
}

func TestProviderRefusalOfTheFinalTurnStillEndsWithSomething(t *testing.T) {
	refusal := &providerretry.ProviderRequestRejectedError{ProviderID: "fixture", Status: 400}
	history := []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Is it safe?"}}
	for _, tc := range []struct {
		name        string
		completions []*modelcall.Completion
		limit       int
		want        string
	}{
		{"nothing retained", nil, 1, "ended without a final answer"},
		{"a retained draft", []*modelcall.Completion{{Content: "The limiter races [read#99:2]."}}, 2, "The limiter races"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newMarkdownRun(t)
			r.withAssembler()
			r.deps.Model.LLM = &refusingFinalTurnClient{sequentialLLMClient: sequentialLLMClient{completions: tc.completions}, refusal: refusal}
			r.deps.Context.Limits = loopTestLimits(tc.limit)
			result, message := r.run(t, history)
			if !strings.Contains(result.LastAssistantContent, tc.want) || message.Grounding == nil || !message.Grounding.HostAssembled {
				t.Fatalf("delivered %q grounding=%+v", result.LastAssistantContent, message.Grounding)
			}
		})
	}
	t.Run("an earlier turn stays a retryable failure", func(t *testing.T) {
		r := newMarkdownRun(t)
		r.withAssembler()
		r.deps.Model.LLM = failingStream{refusal}
		r.deps.Context.Limits = loopTestLimits(5)
		_, err := promptloop.NewPromptLoopForTest(r.deps).Run(t.Context(), promptloop.PromptRunInput{
			SessionID: r.session.ID, Session: r.session, History: history, ProfileID: "coordinator",
			ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: r.session.ID}},
		})
		if !errors.Is(err, refusal) {
			t.Fatalf("err = %v, want the provider's refusal", err)
		}
	})
}

type failingStream struct{ err error }

func (f failingStream) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return nil, f.err
}

func (f failingStream) Stream(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return nil, f.err
}

func TestCloseoutReferencesScopeToCurrentTurnAndCitations(t *testing.T) {
	record := func(handle, path string, count int) evidence.Record {
		body := make([]string, count)
		for i := range body {
			body[i] = fmt.Sprintf("%d|source line %d", i+1, i+1)
		}
		return evidence.Record{Handle: handle, Kind: "read", SourceTool: "read", Shape: evidence.ShapeFileRegion, Path: path, Body: body, LineRanges: []evidence.LineRange{{Start: 1, End: count}}}
	}
	user := api.Message{ID: "ask", Role: api.MessageRoleUser, Content: "Review the implementation."}
	older := api.Message{ID: "older", Role: api.MessageRoleTool, EvidenceHandles: []string{"read#1"}, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Tool: "read"}}
	latest := api.Message{ID: "newer", Role: api.MessageRoleTool, EvidenceHandles: []string{"read#2"}, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Tool: "read"}}
	for _, tc := range []struct {
		name, response                   string
		lines                            int
		fresh, reused, conceptual, force bool
	}{
		{name: "no-tool reply after earlier read", response: "I checked the implementation."},
		{name: "second no-tool report", response: "The original conclusion stands."},
		{name: "current complete read", response: "The implementation is in [read#2:1].", lines: 151, fresh: true},
		{name: "walkthrough fallback excludes old lockfile", response: "The walkthrough is here [read#99:1].", lines: 1145, fresh: true, force: true},
		{name: "reuse an earlier observation", response: "The prior file is [read#1:1].", reused: true},
		{name: "conceptual", response: "A triangle has three sides.", conceptual: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newMarkdownRun(t, &modelcall.Completion{Content: tc.response})
			records := []evidence.Record{record("read#1", "deps.lock", 7)}
			history := []api.Message{older, user}
			if tc.fresh {
				records = append(records, record("read#2", "logic.go", tc.lines))
				history = append(history, latest)
			}
			if tc.conceptual {
				records = nil
				history = []api.Message{user}
			}
			source := markdownRunLedger{evidence.AssembleLedger(records)}
			run.deps.Closeout.EvidenceLedger = source
			if tc.force {
				run.deps.Context.Limits = loopTestLimits(1)
				run.deps.Closeout.AssembleLedgerCloseout = func(ctx context.Context, id, surface string, codes []string, draft guidance.CloseoutDraft, retries int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
					ev, err := guidance.UnionCloseoutEvidence(ctx, source, id, history)
					testutil.FailErr(t, "guidance.UnionCloseoutEvidence failed", err)
					return guidance.AssembleRetainedCloseout(evidence.CitationRoots{}, surface, ev, draft, nil, codes[0], retries)
				}
			}
			_, msg := run.run(t, history)
			requests := run.deps.Model.LLM.(*sequentialLLMClient).requests
			if got := len(requests); got != 1 {
				t.Fatalf("provider requests %d", got)
			}
			delivered := false
			for _, m := range requests[0].Messages {
				if m.Role == api.MessageRoleUser && strings.Contains(m.Content, user.Content) {
					delivered = true
				}
			}
			if !delivered {
				t.Fatal("provider did not receive triggering user request")
			}
			var seq int
			var name, path string
			if err := run.store.DB().QueryRowContext(t.Context(), "pragma database_list").Scan(&seq, &name, &path); err != nil {
				testutil.FailErr(t, "run.store.DB failed", err)
			}
			reopened, err := db.OpenReadOnly(t.Context(), path)
			testutil.FailErr(t, "db.OpenReadOnly failed", err)
			defer reopened.Close()
			reopenedMessages, err := store.ReadMessages(t.Context(), db.New(reopened), run.session.ID)
			testutil.FailErr(t, "store.ReadMessages failed", err)
			var grounded *api.CitationGrounding
			for _, m := range reopenedMessages {
				if m.ID == msg.ID {
					grounded = m.Grounding
				}
			}
			if grounded == nil {
				t.Fatal("reopened answer missing grounding")
			}
			if tc.conceptual || (!tc.fresh && !tc.reused) {
				if !grounded.EvidenceOptional {
					t.Fatalf("expected evidence_optional grounding, got %+v", grounded)
				}
				if len(grounded.EvidenceRecords) != 0 || len(grounded.CitedEvidence) != 0 {
					t.Fatalf("unexpected references attached: records=%+v cited=%+v", grounded.EvidenceRecords, grounded.CitedEvidence)
				}
				return
			}
			if tc.fresh {
				if len(grounded.EvidenceRecords) != 1 || grounded.EvidenceRecords[0].Handle != "read#2" || grounded.EvidenceRecords[0].Path != "logic.go" || grounded.EvidenceRecords[0].Line != 1 || grounded.EvidenceRecords[0].LineEnd != tc.lines {
					t.Fatalf("current-turn evidence_records = %+v, want only read#2 logic.go:1-%d", grounded.EvidenceRecords, tc.lines)
				}
				if len(grounded.CitedEvidence) == 0 {
					t.Fatalf("expected cited_evidence for logic.go, got none: %+v", grounded)
				}
				for _, ref := range grounded.CitedEvidence {
					if ref.Path != "logic.go" {
						t.Fatalf("unrelated cited reference: %+v", ref)
					}
				}
			}
			if tc.reused {
				if !grounded.Traced {
					t.Fatalf("reused citation not traced: %+v", grounded)
				}
				if len(grounded.CitedEvidence) != 1 || grounded.CitedEvidence[0].Handle != "read#1" || grounded.CitedEvidence[0].Path != "deps.lock" {
					t.Fatalf("reused cited_evidence = %+v, want read#1 deps.lock", grounded.CitedEvidence)
				}
				if len(grounded.EvidenceRecords) != 1 || grounded.EvidenceRecords[0].Handle != "read#1" || grounded.EvidenceRecords[0].Path != "deps.lock" {
					t.Fatalf("reused evidence_records = %+v, want read#1 deps.lock", grounded.EvidenceRecords)
				}
			}
			if tc.force {
				if !grounded.HostAssembled {
					t.Fatalf("fallback not marked host_assembled: %+v", grounded)
				}
			}
		})
	}
}

// A partial citation repair must never retarget the valid links next to the
// rejected range. Drive the retained session through rejection and retry.
func TestMarkdownRunRejectsUnissuedTargetsAtomically(t *testing.T) {
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	const valid = "[config.go:107](config.go#L107) and [loader.go:270](loader.go#L270)"
	const report = "Changed [types.go:209-212](types.go#L209-L212), callers " + valid + "."
	const mixed = report + " [cite: c1 => read#8] [cite: c2 => read#8] [cite: c3 => read#8]"
	const repair = "[cite: c1 => read#8]"
	r := newMarkdownRun(t, &modelcall.Completion{Content: report}, &modelcall.Completion{Content: mixed}, &modelcall.Completion{Content: repair})
	r.deps.Context.Limits = loopTestLimits(4)
	mgr := closeouts.New(r.store.Sessions)
	r.deps.Closeout.CloseoutStallState = mgr.CloseoutStallState
	r.deps.Closeout.ClearCloseoutStall = mgr.ClearCloseoutStall
	r.deps.Closeout.MaxCloseoutCitationGroundingRetries = 2
	attempts := 0
	r.deps.Closeout.NoteCloseoutGroundingReject = func(ctx context.Context, id, code, key string, draft guidance.CloseoutDraft, unread []jsonshape.Issue) (int, string) {
		attempt, prev := mgr.NoteCloseoutGroundingReject(ctx, id, code, key, draft, unread)
		attempts++
		held := mgr.CloseoutStallState(ctx, id)
		if attempt != attempts || held.Draft.Synthesis != report || held.Revision != 1 || len(held.RepairIDs) != 1 || held.RepairIDs["c1"] != 1 {
			t.Fatalf("attempt %d damaged retained draft or expanded targets: %q revision=%d targets=%v", attempt, held.Draft.Synthesis, held.Revision, held.RepairIDs)
		}
		return attempt, prev
	}
	var records []evidence.Record
	for _, row := range []struct {
		handle, path string
		line         int
	}{{"read#5", "config.go", 107}, {"read#6", "loader.go", 270}, {"read#7", "types.go", 209}, {"read#8", "types.go", 212}} {
		records = append(records, evidence.Record{Handle: row.handle, Kind: "read", Shape: evidence.ShapeFileRegion, SourceTool: "command", Path: row.path, Body: []string{"observed"}, LineRanges: []evidence.LineRange{{Start: row.line, End: row.line}}, SourceDelivery: &evidence.SourceDelivery{ResponseID: "r", DeliveryID: row.handle, StartLine: row.line, EndLine: row.line, LineNumbered: true}})
	}
	r.deps.Closeout.EvidenceLedger = markdownRunLedger{ledger: evidence.AssembleLedger(records)}
	r.deps.Closeout.EvaluateCloseoutBlock = func(_ context.Context, _ *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
		for _, code := range []policycode.Code{policycode.CitationRepairInvalid, policycode.SynthCitationUnverifiable} {
			if data, ok := gc.RejectData[code.String()]; ok {
				return &oar.Decision{Code: code, Effect: oarcore.EffectBlock, Data: data}, nil
			}
		}
		return nil, nil
	}
	_, message := r.run(t, []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Report the rename and both callers."}})
	if attempts != 2 || len(r.outputs) != 3 || r.outputs[1] != mixed || r.outputs[2] != repair || len(r.versions) != 2 || message.Grounding == nil || !message.Grounding.Traced || message.Grounding.HostAssembled || !strings.Contains(message.Content, "(types.go") || !strings.Contains(message.Content, valid) || strings.Contains(message.Content, "209-212") {
		t.Fatalf("attempts=%d outputs=%q history=%q display=%q grounding=%+v", attempts, r.outputs, r.versions, message.Content, message.Grounding)
	}
}
