package promptloop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestToolResultMessageRetainsProvenanceAfterMetadata(t *testing.T) {
	for _, origin := range []api.MessageOrigin{api.MessageOriginTool, api.MessageOriginRetrieval} {
		t.Run(string(origin), func(t *testing.T) {
			const body = "retrieved content"
			loop := NewPromptLoop(PromptLoopDeps{})
			run := toolInvocation{
				content:  body,
				facts:    guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeCompleted},
				captures: toolCaptures{completion: &api.ToolCompletion{Operation: "fetch", State: "completed"}},
			}
			call := api.ToolCall{ID: "call-1", Name: "fetch_url", Args: map[string]any{"url": "https://example.com"}}
			message := loop.Tools.composeToolResultMessage(t.Context(), nil, "session-1", call, "assistant-1", origin, &run)
			if datamark.Framed(message.Content) != (origin == api.MessageOriginRetrieval) {
				t.Fatalf("origin %s lost its provenance framing: %q", origin, message.Content)
			}
			if !strings.Contains(message.Content, body) || run.content != body {
				t.Fatalf("message=%q receipt content=%q", message.Content, run.content)
			}
			result := message.ToolResult
			if result == nil || result.Content != message.Content || result.ToolCallID != call.ID || result.AssistantMessageID != "assistant-1" || result.Completion == nil {
				t.Fatalf("result metadata or content lost: %+v", result)
			}
			if message.Authority != api.ContentAuthorityNone || message.TrustTier != api.ContentTrustTierUntrusted {
				t.Fatalf("tool content gained authority: %+v", message)
			}
		})
	}
}

func TestOverlayPromotionSurvivesToolResultRoundTrip(t *testing.T) {
	capture := &tools.ToolInvocationOut{OverlayPromotion: &api.OverlayPromotion{
		Files: []api.FileEditSnapshot{{RootID: "root", Path: "new.go", After: "merged"}},
	}}
	result := &api.ToolResult{Content: "promoted", ToolCallID: "merge-call"}
	applyToolResultSidecars(context.Background(), nil, nil, "project", "session", "session",
		"promote_overlay", result.Content, result, toolCapturesFrom(capture))
	raw, err := json.Marshal(result)
	testutil.FailErr(t, "marshal promotion result", err)
	var restored api.ToolResult
	testutil.FailErr(t, "restore promotion result", json.Unmarshal(raw, &restored))
	if restored.OverlayPromotion == nil || restored.OverlayPromotion.Files[0].After != "merged" {
		t.Fatalf("promotion snapshots missing: %#v", restored.OverlayPromotion)
	}
}

func TestWorkerInstructReceiptSurvivesToolResultRoundTrip(t *testing.T) {
	capture := &tools.ToolInvocationOut{Instruction: &api.WorkerInstructReceipt{
		Outcome:        api.WorkerInstructOutcomeStarted,
		Round:          2,
		InstructionSeq: 5,
	}}
	result := &api.ToolResult{Content: "instructed", ToolCallID: "instruct-call"}
	applyToolResultSidecars(context.Background(), nil, nil, "project", "session", "session",
		"instruct_worker", result.Content, result, toolCapturesFrom(capture))
	raw, err := json.Marshal(result)
	testutil.FailErr(t, "marshal instruction result", err)
	var restored api.ToolResult
	testutil.FailErr(t, "restore instruction result", json.Unmarshal(raw, &restored))
	if restored.Instruction == nil || restored.Instruction.Outcome != api.WorkerInstructOutcomeStarted || restored.Instruction.Round != 2 || restored.Instruction.InstructionSeq != 5 {
		t.Fatalf("instruction receipt missing or altered: %#v", restored.Instruction)
	}
}

func TestEvidenceCommitFailureStopsEnrichment(t *testing.T) {
	failure := errors.New("evidence store unavailable")
	loop := NewPromptLoop(PromptLoopDeps{
		Tools: ToolsDeps{
			PolicyCode: stockPolicyCode,
			CommitEvidenceToolResult: func(context.Context, string, *api.Session, string, map[string]any, string, string) (string, string, error) {
				return "", "", failure
			},
		},
	})
	message := api.Message{ID: "result", Content: "observed bytes"}
	enriched := message
	err := loop.Batch.enrichToolRow(t.Context(), "session", &api.Session{ID: "session"},
		"read", map[string]any{"path": "data.json"}, &enriched, nil, true, nil, "", &promptLoopTurnState{})
	if !errors.Is(err, failure) {
		t.Fatalf("evidence failure = %v, want store failure", err)
	}
	if enriched.Content != message.Content || len(enriched.EvidenceHandles) != 0 {
		t.Fatal("failed evidence commit changed the observation")
	}
}

func TestFailedEffectEvidenceRetainsOutcomeWithoutInventingFileProof(t *testing.T) {
	for _, tc := range []struct {
		tool                  string
		invoked, hostAnswered bool
		status                api.InvocationStatus
		want                  bool
	}{
		{"command", true, false, api.InvocationStatusError, true},
		{"verify", true, false, api.InvocationStatusError, true},
		{"verify", false, false, api.InvocationStatusError, false},
		{"verify", true, true, api.InvocationStatusError, false},
		{"git_commit", true, false, api.InvocationStatusError, true},
		{"git_merge", true, false, api.InvocationStatusError, true},
		{"write", true, false, api.InvocationStatusError, false},
		{"read", true, false, api.InvocationStatusError, false},
		{"command", false, false, api.InvocationStatusError, false},
		{"command", true, true, api.InvocationStatusError, false},
		{"command", true, false, api.InvocationStatusInterrupted, false},
	} {
		contract, ok := toolcontract.Lookup(tc.tool)
		if !ok {
			t.Fatalf("missing contract for %s", tc.tool)
		}
		run := toolInvocation{contract: contract, hostAnswered: tc.hostAnswered,
			facts:   guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeError},
			receipt: &api.InvocationReceipt{Invoked: tc.invoked, Status: tc.status}}
		if got := toolEvidenceEligible(run, tc.tool, nil); got != tc.want {
			t.Fatalf("case %+v: eligible=%v", tc, got)
		}
	}
}

// A yielded process reaches the wire as a typed field.
func TestApplyToolResultSidecars_stampsProcessHandle(t *testing.T) {
	tr := &api.ToolResult{Content: `{"running":true,"handle":"h-1"}`, ToolCallID: "call-1"}
	applyToolResultSidecars(
		context.Background(), nil, nil, "proj-1", "root-1", "root-1",
		"command", `{"running":true,"handle":"h-1"}`, tr,
		toolCaptures{process: &api.ToolProcessHandle{Handle: "h-1", Running: true}},
	)
	if tr.Process == nil {
		t.Fatal("tool result carries no process handle")
	}
	if tr.Process.Handle != "h-1" || !tr.Process.Running {
		t.Fatalf("process = %+v want h-1/running", tr.Process)
	}
}

// Finished calls leave the process field unset.
func TestApplyToolResultSidecars_leavesProcessUnsetWhenNothingRan(t *testing.T) {
	tr := &api.ToolResult{Content: `{"exit_code":0}`, ToolCallID: "call-1"}
	applyToolResultSidecars(
		context.Background(), nil, nil, "proj-1", "root-1", "root-1",
		"command", `{"exit_code":0}`, tr, toolCaptures{},
	)
	if tr.Process != nil {
		t.Fatalf("finished call stamped a process handle: %+v", tr.Process)
	}
}

func TestInvocationOwnerRefPrefersHandlerCapture(t *testing.T) {
	result := &api.ToolResult{Dispatch: &api.WorkerDispatch{WorkerID: "projected-job"}}
	if got := invocationOwnerRef("owner-job", result); got != "owner-job" {
		t.Fatalf("owner ref = %q", got)
	}
}

func TestApplyToolResultSidecarsRetainsResolvedSubject(t *testing.T) {
	out := &tools.ToolInvocationOut{DisplaySubject: "./task den:test:fast"}
	result := &api.ToolResult{Tool: "command_output", ToolArgs: map[string]any{"handle": "exact-handle"}}
	applyToolResultSidecars(t.Context(), nil, nil, "project", "session", "session", "command_output", "done", result, toolCapturesFrom(out))
	if result.DisplaySubject != out.DisplaySubject || result.ToolArgs["handle"] != "exact-handle" {
		t.Fatalf("resolved target or routing identity lost: %+v", result)
	}
}

func TestInvocationIsolationOfBindsPreOwnerAndAttemptedEffectOutcomes(t *testing.T) {
	tests := []struct {
		name        string
		run         toolInvocation
		code        string
		disposition isolation.Disposition
	}{
		{
			name: "pre-owner failure",
			run: toolInvocation{failure: &api.InvocationFailure{
				Code: policycode.SandboxWriteRootDenied.String(), Class: api.FailureClassIsolationRejection,
			}},
			code: policycode.SandboxWriteRootDenied.String(), disposition: isolation.DispositionHumanDecision,
		},
		{
			name: "attempted effect",
			run:  toolInvocation{facts: guidance.ToolResultFacts{}.WithCode(policycode.SandboxTryWriteRoot)},
			code: policycode.SandboxTryWriteRoot.String(), disposition: isolation.DispositionRetry,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := invocationIsolationOf(test.run)
			if got == nil || got.Code != test.code || got.Disposition != string(test.disposition) {
				t.Fatalf("isolation outcome = %+v, want %s/%s", got, test.code, test.disposition)
			}
		})
	}
}

// A review raised at the owner's effect seam refuses an operation whose owner
// already ran: the refusal stays a terminal isolation rejection with invoked set.
func TestOwnerSeamTerminalRefusalKeepsInvokedIsolationRejection(t *testing.T) {
	contract, ok := toolcontract.Lookup("write")
	if !ok {
		t.Fatal("missing contract for write")
	}
	loop := NewPromptLoopForTest(PromptLoopDeps{})
	runErr := toolrejection.RenderReject(&toolrejection.ToolReject{
		Code: policycode.SandboxControlPlaneDenied, Data: map[string]any{"path": "/state/approvals.yaml", "tool": "write"},
	}, nil)
	run := loop.Tools.finalizeToolRun(t.Context(), &api.Session{ID: "session"}, completedToolRun{
		sessionID: "session", call: api.ToolCall{ID: "call", Name: "write"}, contract: contract,
		toolCtx: tools.ToolContext{
			Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{OwnerInvoked: true}},
		},
		runErr: runErr, startedAt: time.Now(),
	})
	if run.reject == nil || !run.invoked || run.failure == nil ||
		run.failure.Code != policycode.SandboxControlPlaneDenied.String() ||
		run.failure.Class != api.FailureClassIsolationRejection || run.failure.Retryable {
		t.Fatalf("owner-seam refusal = invoked %v failure %+v", run.invoked, run.failure)
	}
	got := invocationIsolationOf(run)
	if got == nil || got.Code != policycode.SandboxControlPlaneDenied.String() ||
		got.Disposition != string(isolation.DispositionControlPlane) {
		t.Fatalf("isolation outcome = %+v", got)
	}
}

func TestPortableProgramDoesNotScrapePrintedPathsIntoSourceEvidence(t *testing.T) {
	calls := 0
	loop := NewPromptLoop(PromptLoopDeps{Tools: ToolsDeps{PolicyCode: stockPolicyCode, CommitEvidenceToolResult: func(context.Context, string, *api.Session, string, map[string]any, string, string) (string, string, error) {
		calls++
		return "command#1", "scraped legacy body", nil
	}}})
	printed := "cat src/unseen.go\nsrc/unseen.go:42: claimed text"
	portable := api.Message{Content: printed, ToolResult: &api.ToolResult{Content: printed, CommandProgram: &api.CommandProgramReceipt{ID: "program-receipt", ParentReceiptID: "actual-model-parent"}}}
	err := loop.Batch.tagToolHandleOnCommit(t.Context(), "session", &api.Session{ID: "session"}, "command", map[string]any{"command": "external -- fixture-program"}, &portable, true, nil)
	if err != nil {
		t.Fatalf("commit portable result: %v", err)
	}
	if calls != 0 || len(portable.EvidenceHandles) != 0 || portable.Content != printed {
		t.Fatal("portable external stdout populated legacy source evidence")
	}
	legacy := api.Message{Content: printed, ToolResult: &api.ToolResult{Content: printed}}
	err = loop.Batch.tagToolHandleOnCommit(t.Context(), "session", &api.Session{ID: "session"}, "command", map[string]any{"command": "cat src/unseen.go"}, &legacy, true, nil)
	if err != nil {
		t.Fatalf("preserve current restricted command: %v", err)
	}
	if calls != 1 || len(legacy.EvidenceHandles) != 1 {
		t.Fatal("existing restricted command evidence behavior disappeared")
	}

	delivered := api.Message{
		Content:         `{"program_id":"p1","stdout":"package main\n"}`,
		EvidenceHandles: []string{"read#1"},
		ToolResult: &api.ToolResult{
			Content:        `{"program_id":"p1","stdout":"package main\n"}`,
			CommandProgram: &api.CommandProgramReceipt{ID: "program-receipt", ParentReceiptID: "actual-model-parent"},
		},
	}
	err = loop.Batch.tagToolHandleOnCommit(t.Context(), "session", &api.Session{ID: "session"}, "command", map[string]any{"command": "cat main.go"}, &delivered, true, nil)
	if err != nil {
		t.Fatalf("commit portable source delivery result: %v", err)
	}
	wantTagged := "[read#1]\n{\"program_id\":\"p1\",\"stdout\":\"package main\\n\"}"
	if calls != 1 || delivered.Content != wantTagged || delivered.ToolResult.Content != wantTagged {
		t.Fatalf("portable confirmed source delivery handle not prepended: calls=%d content=%q", calls, delivered.Content)
	}
}

func TestFinalizeToolRunMergesEffectsFactsOnce(t *testing.T) {
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("missing contract for command")
	}
	var seenFacts guidance.ToolResultFacts
	enrichCalls := 0
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Tools: ToolsDeps{
			EnrichToolOutput: func(_ context.Context, _ *api.Session, _ string, _ map[string]any, content string, facts guidance.ToolResultFacts, _ *api.ToolCompletion, _ int) (string, guidance.ToolResultFacts) {
				enrichCalls++
				seenFacts = facts
				return content, facts
			},
		},
	})
	out := &tools.ToolInvocationOut{
		OwnerInvoked: true,
		Facts: guidance.ToolResultFacts{}.
			WithFeedback(policycode.GrepStoppedFiles, map[string]any{"k": "v"}, nil).
			WithRendered(policycode.GrepStoppedFiles).
			WithPythonReferencePlaces(guidance.PythonReferencePlaces{ExecutionID: "exec-1"}),
	}
	out.Facts.SourceNav = guidance.SourceNavObservation{
		CaptureWorkElapsed: 9 * time.Millisecond,
		Reads:              []guidance.SourceNavReadWindow{{RootID: "r1", ViewID: "primary", Path: "pkg/a.go", Revision: "rev-1", FirstLine: 1, LastLine: 10}},
		AreaReads:          []guidance.SourceNavAreaRead{{RootID: "r1", ViewID: "primary", Dir: "pkg", Path: "pkg/a.go", Revision: "rev-1", FirstLine: 1, LastLine: 10}},
	}

	res := loop.Tools.finalizeToolRun(t.Context(), &api.Session{ID: "session", ProjectID: "proj"}, completedToolRun{
		sessionID: "session",
		call:      api.ToolCall{ID: "call-1", Name: "command"},
		contract:  contract,
		output:    "ok",
		toolCtx:   tools.ToolContext{Effects: tools.InvocationEffects{Out: out}},
		startedAt: time.Now(),
	})

	if enrichCalls != 1 {
		t.Fatalf("expected EnrichToolOutput called once, got %d", enrichCalls)
	}
	if len(seenFacts.Codes) != 1 || seenFacts.Codes[0] != policycode.GrepStoppedFiles ||
		len(seenFacts.Feedback) != 1 || len(seenFacts.Rendered) != 1 ||
		len(seenFacts.PythonUnresolvedPlaces) != 1 || seenFacts.PythonUnresolvedPlaces[0].ExecutionID != "exec-1" {
		t.Fatalf("non-navigation facts not merged cleanly once: %+v", seenFacts)
	}
	if len(res.facts.SourceNav.Reads) != 1 || len(res.facts.SourceNav.AreaReads) != 1 || res.facts.SourceNav.CaptureWorkElapsed != 9*time.Millisecond {
		t.Fatalf("finalizeToolRun doubled SourceNav facts: reads=%d areas=%d elapsed=%v",
			len(res.facts.SourceNav.Reads), len(res.facts.SourceNav.AreaReads), res.facts.SourceNav.CaptureWorkElapsed)
	}
}

// The executable-fact invariant reads these producers from the external test
// package, which can import the call parser without an import cycle.
var (
	SpillHintVars      = spillHintVars
	EvidenceRecallCall = evidenceRecallCall
	OverlayPreviewCall = overlayPreviewCall
)
