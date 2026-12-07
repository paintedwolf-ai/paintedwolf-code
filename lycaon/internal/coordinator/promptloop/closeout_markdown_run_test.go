package promptloop_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonshape"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/closeoutevidence"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/vocabulary"
	"github.com/lycaon/lycaon/internal/watch"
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

// newMarkdownRun drives the loop with a redacting store and a fixed ledger; the
// first model response follows whatever history the caller gives Run.
func newMarkdownRun(t *testing.T, completions ...*modelcall.Completion) *markdownRun {
	t.Helper()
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
	deps.Context.PromptTurnSurface = func(string) string { return "implement_synthesis" }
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
		if gc.Rejection.RejectObservation == guidance.PresentationObservation(guidance.PresentImageUnobservedCode) {
			return &oar.Decision{Code: guidance.PresentImageUnobservedCode, Effect: oar.EffectBlock, Data: gc.RejectData[guidance.PresentImageUnobservedCode]}, nil
		}
		if len(gc.Grounding.UnobservedCitedHandles) == 0 {
			return nil, nil
		}
		return &oar.Decision{Code: guidance.SynthHandleNotInLegsCode, Effect: oar.EffectBlock, Data: gc.RejectData[guidance.SynthHandleNotInLegsCode]}, nil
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

// D2, D5: over Markdown the real run commits a grounded completion report that
// satisfies topology_report_delivered.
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

// AC-CLO-02: a tool-free reply is published, honestly evidence-optional, and delivers no report.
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

// Decision 003: training reads model_outputs for the screened text exactly as the
// model wrote it, citations and directives included; messages hold what the user
// reads. Decision 004: the parse runs on that screened revision, so a redaction that
// shifts bytes cannot shift a citation.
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

// AC-CLO-06, AC-CLO-11: a repair runs through the real loop; the rejected raw draft
// stays for inspection, training keeps both responses, and the narrative is the
// first response's.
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

// A JSON-only response states nothing the host can accept: no report is delivered
// and no grounding claims otherwise.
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

// Replay reads the row, which holds what the user was shown. A coordinator's raw
// nodes never sit in the replay cache for a reconnect to pick up.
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

// An unobserved image is refused and its retry replaces the body. The delivered
// answer is the retry's, with nothing left of the fake capture.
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

// A refused citation on the turn's last iteration was once a lost answer: the repair
// kick went out, no turn was left to read it, and the run failed with no message.
func TestFinalTurnRefusalStillDeliversTheAnswer(t *testing.T) {
	const statement = "The limiter reads left outside its lock"
	for _, tc := range []struct {
		name, response string
		code           string
		present        string
	}{
		{"invalid citation", statement + " [read#99:2].", guidance.SynthHandleNotInLegsCode, statement + "."},
		{"unverifiable range", statement + " [a.go:2-9].", guidance.SynthCitationUnverifiableCode, statement + "."},
		{"presentation refusal", statement + " [read#1:2].\n\n![chart](https://example.test/unseen.png)", guidance.PresentImageUnobservedCode, statement},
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
					return &oar.Decision{Code: guidance.SynthCitationUnverifiableCode, Effect: oar.EffectBlock, Data: gc.RejectData[guidance.SynthCitationUnverifiableCode]}, nil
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

// With a turn left, the same refusal still earns the repair.
func TestRefusalWithATurnLeftStillRepairs(t *testing.T) {
	r := newMarkdownRun(t, &modelcall.Completion{Content: "It holds [read#99:2]."}, &modelcall.Completion{Content: "[cite: c1 => read#1:2]"})
	r.deps.Context.Limits = loopTestLimits(2)
	result, message := r.run(t, []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Does it hold?"}})
	if message.Grounding == nil || message.Grounding.HostAssembled || !strings.Contains(result.LastAssistantContent, "a.go:2") {
		t.Fatalf("repair turn did not land: %q grounding=%+v", result.LastAssistantContent, message.Grounding)
	}
}

// withAssembler wires the assembler a live session has.
func (r *markdownRun) withAssembler() {
	ledger := r.deps.Closeout.EvidenceLedger.(markdownRunLedger).ledger
	r.deps.Closeout.AssembleLedgerCloseout = func(_ context.Context, _, surface string, codes []string, draft guidance.CloseoutDraft, retries int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
		return guidance.AssembleRetainedCloseout(evidence.CitationRoots{}, surface, guidance.CloseoutEvidence{Ledger: ledger}, draft, nil, codes[len(codes)-1], retries)
	}
}

// A final turn the model spends on a tool call has no answer to assemble, which is how
// 2 of 4 capped live runs ended. The user gets the retained draft or an honest closing.
func TestFinalTurnWithNoAnswerStillEndsWithSomething(t *testing.T) {
	toolOnly := &modelcall.Completion{ToolCalls: []api.ToolCall{{ID: "c1", Name: "read", Args: map[string]any{"path": "a.go"}}}}
	for _, tc := range []struct {
		name        string
		completions []*modelcall.Completion
		limit       int
		want        string
	}{
		{"a tool call and nothing else", []*modelcall.Completion{toolOnly}, 1, "ended without a final answer"},
		{"an empty reply", []*modelcall.Completion{{}}, 1, "ended without a final answer"},
		{"a refused answer, then a tool call", []*modelcall.Completion{{Content: "The limiter races [read#99:2]."}, toolOnly}, 2, "The limiter races"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newMarkdownRun(t, tc.completions...)
			r.withAssembler()
			r.deps.Context.Limits = loopTestLimits(tc.limit)
			result, message := r.run(t, []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Is it safe?"}})
			if !strings.Contains(result.LastAssistantContent, tc.want) {
				t.Fatalf("delivered %q, want %q", result.LastAssistantContent, tc.want)
			}
			if message.Grounding == nil || !message.Grounding.HostAssembled || message.Grounding.Traced {
				t.Fatalf("not marked host assembled: %+v", message.Grounding)
			}
		})
	}
}

// The workflow live shape, through the loop and the real kick: a coordinate on a worker's
// record that no numbered record shows. The feedback names the repair and that repair lands.
func TestWorkerCoordinateRepairsToTheOfferedBareHandle(t *testing.T) {
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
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
	r.deps.Closeout.RenderHostKick = func(ctx context.Context, reader prompts.Reader, id string, data map[string]any) (string, error) {
		rendered, err := engine.RenderKick(ctx, reader, id, data)
		kick = rendered
		return rendered, err
	}
	evaluate := r.deps.Closeout.EvaluateCloseoutBlock
	r.deps.Closeout.EvaluateCloseoutBlock = func(ctx context.Context, sess *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
		if gc.Grounding.CitationUnverifiable {
			return &oar.Decision{Code: guidance.SynthCitationUnverifiableCode, Effect: oar.EffectBlock, Data: gc.RejectData[guidance.SynthCitationUnverifiableCode]}, nil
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

// refusingFinalTurnClient answers until a request forbids tools, then refuses it, as an
// API that needs definitions beside tool history would.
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
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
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

type watchPromptHarness struct {
	store           *store.Repositories
	session         *api.Session
	watches         *watch.Store
	clock           *testutil.FakeClock
	ceSvc           *closeoutevidence.Service
	deps            promptloop.PromptLoopDeps
	pendingWatch    inject.WatchDelivery
	deliveredBlocks []string
	noteWithheld    []string
}

func newWatchPromptHarness(t *testing.T, completions ...*modelcall.Completion) *watchPromptHarness {
	t.Helper()
	repos := storetest.New(t, "project")
	repos.SetDataDir(t.TempDir())
	sess, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "project")
	testutil.FailErr(t, "create session", err)

	clock := testutil.NewFakeClock(time.Date(2026, 12, 6, 17, 19, 0, 0, time.UTC))
	ws := watch.NewStore(repos.DB(), clock)
	ws.SetMatchReceiptMint(repos.Evidence.MintWatchMatchReceiptTx)

	ceSvc := closeoutevidence.New(repos.Sessions, repos.Evidence)
	ceSvc.SetWatchMatches(ws)

	delivery := &watch.Delivery{Store: ws}
	h := &watchPromptHarness{
		store:   repos,
		session: sess,
		watches: ws,
		clock:   clock,
		ceSvc:   ceSvc,
	}

	reg := toolstest.NewRegistry()
	testutil.FailErr(t, "register recall", reg.Register("recall", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return `{"ok":true}`, nil
	}))

	reqSeq := 0
	deps := promptloop.StoreDeps(repos)
	deps.Model.LLM = &sequentialLLMClient{completions: completions}
	deps.Context.Tools = reg
	deps.Context.Policy = &recordingToolPolicy{}
	deps.Context.PromptTurnSurface = func(string) string { return "implement_investigate" }
	deps.Context.BuildMessages = func(ctx context.Context, s *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
		reqSeq++
		d, err := delivery.PrepareWatches(ctx, s, fmt.Sprintf("req-%d", reqSeq))
		if err != nil {
			return nil, err
		}
		h.pendingWatch = d
		out := append([]api.Message(nil), history...)
		if d.Block != "" {
			h.deliveredBlocks = append(h.deliveredBlocks, d.Block)
			out = append(out, api.Message{Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: d.Block})
		}
		return out, nil
	}
	deps.Context.CommitTurnContext = func(ctx context.Context, sessionID, _ string) error {
		if h.pendingWatch.DeliveryID == "" {
			return nil
		}
		err := delivery.CommitWatches(ctx, sessionID, h.pendingWatch)
		h.pendingWatch = inject.WatchDelivery{}
		return err
	}

	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hints", err)
	deps.Closeout.HintConfig = hints
	deps.Closeout.RejectFmt = guidance.NewStaticRejectFormatter(hints)
	deps.Closeout.EvidenceLedger = ceSvc
	deps.Closeout.CitationRoots = func(context.Context, *api.Session) evidence.CitationRoots { return evidence.CitationRoots{} }
	deps.Closeout.EvaluateMidTurnNote = func(_ context.Context, _ *api.Session, gc *oar.GuardContext) error {
		h.noteWithheld = append(h.noteWithheld, gc.Rejection.RejectObservation)
		return nil
	}
	h.deps = deps
	return h
}

func (h *watchPromptHarness) run(t *testing.T, history []api.Message) (*promptloop.PromptRunResult, []api.Message) {
	t.Helper()
	ctx := t.Context()
	exec, err := h.store.Turns.BeginTurn(ctx, store.TurnStart{
		SessionID: h.session.ID, ProjectID: h.session.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
	})
	testutil.FailErr(t, "begin turn", err)
	res, err := promptloop.NewPromptLoopForTest(h.deps).Run(ctx, promptloop.PromptRunInput{
		SessionID: h.session.ID, Session: h.session, TurnID: exec.Turn.ID, AttemptID: exec.Attempt.ID,
		History: history, ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.session.ID, ProjectID: h.session.ProjectID}},
	})
	testutil.FailErr(t, "run prompt loop", err)
	msgs, err := h.store.Transcript.GetMessages(ctx, h.session.ID)
	testutil.FailErr(t, "read transcript", err)
	return res, msgs
}

// TestPromptLoopSameRequestWatchBlockCloseoutAndNote covers the observed case end to end:
// a request carries "- [watch_match#1] ...", CommitTurnContext commits the delivery before
// auditing, and both a closeout and a mid-turn note beside a tool call citing [watch_match#1]
// are stored as traced with watch_match#1 in cited_evidence.
func TestPromptLoopSameRequestWatchBlockCloseoutAndNote(t *testing.T) {
	t.Run("closeout", func(t *testing.T) {
		h := newWatchPromptHarness(t, &modelcall.Completion{
			Content: "The old server has stopped [watch_match#1].",
		})
		intentAt := h.clock.Now()
		h.clock.Advance(2 * time.Second)

		owner := watch.Owner{ProjectID: h.session.ProjectID, SessionID: h.session.ID}
		reg, err := h.watches.Register(t.Context(), watch.RegisterRequest{
			Owner:      owner,
			Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"srv-1"}}},
		})
		testutil.FailErr(t, "register watch", err)
		_, _, err = h.watches.RecordMatch(t.Context(), reg.WatchID, watch.MatchInput{
			SourceKind:   "process_done",
			OccurrenceID: "process_done:srv-1",
			Outcome:      "failed",
			Evidence:     map[string]any{"exit_code": 130, "termination": "stopped_by_agent"},
		}, nil)
		testutil.FailErr(t, "record watch match", err)

		res, msgs := h.run(t, []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Restart the server.", CreatedAt: intentAt}})
		if len(h.deliveredBlocks) != 1 {
			t.Fatalf("delivered watch blocks = %d, want 1", len(h.deliveredBlocks))
		}
		var closeout api.Message
		for _, m := range msgs {
			if m.ID == res.LastAssistantID {
				closeout = m
			}
		}
		if closeout.Content != "The old server has stopped." {
			t.Fatalf("closeout content = %q, want %q", closeout.Content, "The old server has stopped.")
		}
		if closeout.Grounding == nil || !closeout.Grounding.Traced || closeout.Grounding.EvidenceOptional {
			t.Fatalf("closeout grounding = %+v, want Traced=true EvidenceOptional=false", closeout.Grounding)
		}
		if len(closeout.Grounding.CitedEvidence) != 1 || closeout.Grounding.CitedEvidence[0].Handle != "watch_match#1" {
			t.Fatalf("closeout cited_evidence = %+v, want [watch_match#1]", closeout.Grounding.CitedEvidence)
		}
	})

	t.Run("mid_turn_note_beside_tool_call", func(t *testing.T) {
		h := newWatchPromptHarness(t,
			&modelcall.Completion{
				Content:   "The old server has stopped [watch_match#1].",
				ToolCalls: []api.ToolCall{{ID: "tc-1", Name: "recall", Args: map[string]any{"query": "handle:watch_match#1"}}},
			},
			&modelcall.Completion{
				Content: "Confirmed the old server stopped [watch_match#1].",
			},
		)
		intentAt := h.clock.Now()
		h.clock.Advance(2 * time.Second)

		owner := watch.Owner{ProjectID: h.session.ProjectID, SessionID: h.session.ID}
		reg, err := h.watches.Register(t.Context(), watch.RegisterRequest{
			Owner:      owner,
			Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"srv-1"}}},
		})
		testutil.FailErr(t, "register watch", err)
		_, _, err = h.watches.RecordMatch(t.Context(), reg.WatchID, watch.MatchInput{
			SourceKind:   "process_done",
			OccurrenceID: "process_done:srv-1",
			Outcome:      "failed",
			Evidence:     map[string]any{"exit_code": 130, "termination": "stopped_by_agent"},
		}, nil)
		testutil.FailErr(t, "record watch match", err)

		_, msgs := h.run(t, []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Restart the server.", CreatedAt: intentAt}})
		if len(h.deliveredBlocks) != 1 {
			t.Fatalf("delivered watch blocks = %d, want 1", len(h.deliveredBlocks))
		}
		var note api.Message
		foundNote := false
		for _, m := range msgs {
			if api.IsAgentNoteMessage(m) {
				note = m
				foundNote = true
			}
		}
		if !foundNote {
			t.Fatalf("expected published agent_note row, withheld=%v", h.noteWithheld)
		}
		if note.Grounding == nil || !note.Grounding.Traced || note.Grounding.EvidenceOptional {
			t.Fatalf("note grounding = %+v, want Traced=true EvidenceOptional=false", note.Grounding)
		}
		if len(note.Grounding.CitedEvidence) != 1 || note.Grounding.CitedEvidence[0].Handle != "watch_match#1" {
			t.Fatalf("note cited_evidence = %+v, want [watch_match#1]", note.Grounding.CitedEvidence)
		}
	})
}

// TestPromptLoopWakeTurnFirstTextMidTurnNoteRequiresCitation proves that notes
// and closeouts share one citation-requirement rule: on a wake turn whose first
// text is a mid-turn note (no tool calls yet), an uncited note is withheld while
// a note citing [watch_match#1] is published as traced.
func TestPromptLoopWakeTurnFirstTextMidTurnNoteRequiresCitation(t *testing.T) {
	setupWakeTurn := func(t *testing.T, completions ...*modelcall.Completion) (*watchPromptHarness, []api.Message) {
		t.Helper()
		h := newWatchPromptHarness(t, completions...)
		wakeOpenedAt := h.clock.Now()
		h.clock.Advance(time.Second)

		owner := watch.Owner{ProjectID: h.session.ProjectID, SessionID: h.session.ID}
		reg, err := h.watches.Register(t.Context(), watch.RegisterRequest{
			Owner:      owner,
			Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"srv-wake"}}},
			Delivery:   watch.DeliveryWake,
		})
		testutil.FailErr(t, "register wake watch", err)
		_, _, err = h.watches.RecordMatch(t.Context(), reg.WatchID, watch.MatchInput{
			SourceKind:   "process_done",
			OccurrenceID: "process_done:srv-wake",
			Outcome:      "failed",
			Evidence:     map[string]any{"exit_code": 1},
		}, nil)
		testutil.FailErr(t, "record wake match", err)

		var wakeText string
		ok, err := watch.TryScheduleAmbientWake(t.Context(), h.watches, h.session.ID, watch.AmbientWakeGate{
			DispatchTurn: func(_ context.Context, _, _, text string, onAdmitted func() error) error {
				wakeText = text
				return onAdmitted()
			},
		})
		testutil.FailErr(t, "schedule wake", err)
		if !ok {
			t.Fatal("expected ambient wake to admit")
		}
		history := []api.Message{{
			ID: "wake-1", Role: api.MessageRoleUser, Origin: api.MessageOriginHost,
			Kind: api.MessageKindHostLoopWake, Content: wakeText, CreatedAt: wakeOpenedAt,
		}}
		return h, history
	}

	t.Run("uncited_note_withheld", func(t *testing.T) {
		h, history := setupWakeTurn(t,
			&modelcall.Completion{
				Content:   "Checking why the server stopped.",
				ToolCalls: []api.ToolCall{{ID: "tc-1", Name: "recall", Args: map[string]any{"query": "handle:watch_match#1"}}},
			},
			&modelcall.Completion{
				Content: "The server stopped [watch_match#1].",
			},
		)
		_, msgs := h.run(t, history)
		for _, m := range msgs {
			if api.IsAgentNoteMessage(m) {
				t.Fatalf("expected uncited wake-turn note to be withheld, but published %+v", m)
			}
		}
		if len(h.noteWithheld) != 1 || h.noteWithheld[0] != "mid_turn_note_ungrounded" {
			t.Fatalf("withheld codes = %v, want [mid_turn_note_ungrounded]", h.noteWithheld)
		}
	})

	t.Run("cited_note_published", func(t *testing.T) {
		h, history := setupWakeTurn(t,
			&modelcall.Completion{
				Content:   "The server stopped [watch_match#1].",
				ToolCalls: []api.ToolCall{{ID: "tc-1", Name: "recall", Args: map[string]any{"query": "handle:watch_match#1"}}},
			},
			&modelcall.Completion{
				Content: "Confirmed server stop [watch_match#1].",
			},
		)
		_, msgs := h.run(t, history)
		var note api.Message
		found := false
		for _, m := range msgs {
			if api.IsAgentNoteMessage(m) {
				note = m
				found = true
			}
		}
		if !found {
			t.Fatalf("expected cited wake-turn note to publish, withheld=%v", h.noteWithheld)
		}
		if note.Grounding == nil || !note.Grounding.Traced || len(note.Grounding.CitedEvidence) != 1 || note.Grounding.CitedEvidence[0].Handle != "watch_match#1" {
			t.Fatalf("note grounding = %+v, want traced with watch_match#1", note.Grounding)
		}
	})
}
