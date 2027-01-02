package wiring

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/limits"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A report phase with nothing to cite must still end: a reply that cites nothing is not
// the report, and the run reaches a host-assembled or refused report within its budgets
// rather than idling with the gate open.
func TestNothingCitedReplyInAReportPhaseStillEndsInAReport(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reply    string
		controls workflowdef.ManifestControls
		// maxCalls bounds model turns for the report: none beyond the reply unless a
		// document is owed. Starting the run wakes the coordinator, so the prompt
		// may take one more turn after the run has ended.
		maxCalls  int
		assembled bool
		verified  string
	}{
		{name: "plain reply", reply: "Nothing to report.", maxCalls: 1, assembled: true},
		{name: "literal verify reply", reply: "Nothing could be checked.\n[verify: blocked - No source was reachable]", maxCalls: 1, assembled: true},
		{
			name: "report document owed", reply: "Nothing to report.", maxCalls: limits.DefaultReportDocumentRetries + 1,
			controls: workflowdef.ManifestControls{Report: &workflowdef.ReportControls{Enabled: true}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controls := tc.controls
			controls.PhaseAdvance = workflowdef.PhaseAdvanceHost
			manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
				ID: "report-only", Version: "1.0.0", Controls: controls,
				PhaseDefs: []workflowdef.PhaseDef{
					{ID: "report", CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"topology_report_delivered"}},
					{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
				},
			})
			reply := func(modelcall.CompletionRequest) string { return tc.reply }
			script := &CitableScriptLLM{}
			for range 8 {
				script.Steps = append(script.Steps, CitableStep{Text: reply})
			}
			h := BuildForTest(t, WithLLMClient(script), WithManifestRegistry(map[string]workflowdef.Manifest{manifest.ID + "@" + manifest.Version: manifest}))
			ctx := h.OwnerCtx(t, t.Context())
			sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, t.TempDir())
			testutil.FailErr(t, "create session", err)
			run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "Report."})
			testutil.FailErr(t, "start run", err)
			_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Deliver it.")
			testutil.FailErr(t, "prompt", err)

			current, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "read run", err)
			msgs, err := h.Sessions.Manager.Runner.Transcript.GetMessages(ctx, sess.ID)
			testutil.FailErr(t, "read messages", err)
			var last *wire.Message
			for i := range msgs {
				// Once the start wake has ended the run, the prompt's reply belongs to no run.
				if msgs[i].Kind == wire.MessageKindCompletionReport && msgs[i].WorkflowRunID == run.ID {
					last = &msgs[i]
				}
			}
			script.mu.Lock()
			calls := script.next
			script.mu.Unlock()
			if !current.Status.IsTerminal() || calls > tc.maxCalls+1 {
				rows := make([]string, 0, len(msgs))
				for _, msg := range msgs {
					rows = append(rows, string(msg.Role)+"/"+string(msg.Kind)+": "+msg.Content)
				}
				t.Fatalf("status=%s phase=%s after %d model calls, want a terminal run within %d; rows %q", current.Status, current.CurrentPhase, calls, tc.maxCalls+1, rows)
			}
			if !tc.assembled {
				return
			}
			if current.Status != wire.WorkflowRunStatusComplete || last == nil || last.Grounding == nil {
				t.Fatalf("status=%s report=%+v", current.Status, last)
			}
			g := last.Grounding
			if !g.HostAssembled || g.Traced || g.EvidenceOptional {
				t.Fatalf("grounding = %+v, want an honest host assembly", g)
			}
		})
	}
}

// The host settled an assembled report, so a new user message starts clean: the next
// request carries no post-turn feedback about the assembled turn.
func TestHostAssembledReportLeavesNoFeedbackForTheNextRequest(t *testing.T) {
	const feedbackCode = "AMBIENT_UNGROUNDED_COMPLETION"
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "report-only", Version: "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "report", CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"topology_report_delivered"}},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	var carried atomic.Int32
	reply := func(req modelcall.CompletionRequest) string {
		for _, msg := range req.Messages {
			if strings.Contains(msg.Content, feedbackCode) {
				carried.Add(1)
			}
		}
		return "Nothing to report."
	}
	script := &CitableScriptLLM{}
	for range 8 {
		script.Steps = append(script.Steps, CitableStep{Text: reply})
	}
	h := BuildForTest(t, WithLLMClient(script), WithManifestRegistry(map[string]workflowdef.Manifest{manifest.ID + "@" + manifest.Version: manifest}))
	ctx := h.OwnerCtx(t, t.Context())
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, t.TempDir())
	testutil.FailErr(t, "create session", err)
	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "Report."})
	testutil.FailErr(t, "start run", err)
	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Deliver it.")
	testutil.FailErr(t, "prompt", err)
	current, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "read run", err)
	if !current.Status.IsTerminal() {
		t.Fatalf("status = %s, want the assembled report to end the run", current.Status)
	}
	script.mu.Lock()
	before := script.next
	script.mu.Unlock()
	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "An unrelated question.")
	testutil.FailErr(t, "next prompt", err)
	script.mu.Lock()
	after := script.next
	script.mu.Unlock()
	if after <= before {
		t.Fatal("the next prompt made no scripted request, so nothing was inspected")
	}
	msgs, err := h.Sessions.Manager.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read messages", err)
	stored := 0
	for _, msg := range msgs {
		if strings.Contains(msg.Content, feedbackCode) {
			stored++
		}
	}
	if carried.Load() != 0 || stored != 0 {
		t.Fatalf("feedback %s reached %d requests and %d stored rows", feedbackCode, carried.Load(), stored)
	}
}

// A single current settled check failure permits a plain blocked report in an
// earlier workflow phase without verification directives, keeping the durable
// workflow run active until a passing check on the current source allows
// advancing to the report phase and completing. Literal [verify: ...] text
// survives untouched, and legacy grounding_json rows with "verification"
// deserialize cleanly.
func TestBlockedReportPreservesDurableWorkflowStateAndResumes(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "verify-then-report",
		Version: "1.0.0",
		Controls: workflowdef.ManifestControls{
			PhaseAdvance: workflowdef.PhaseAdvanceHost,
		},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "implement", CompleteWhen: "evidence_passed:verify", Closeout: workflowdef.CloseoutGated},
			{ID: "report", CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"topology_report_delivered"}},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	script := &CitableScriptLLM{}
	h := BuildForTest(t, WithoutCoordinatorLoop(), WithLLMClient(script), WithManifestRegistry(map[string]workflowdef.Manifest{
		manifest.ID + "@" + manifest.Version: manifest,
	}))
	ctx := h.OwnerCtx(t, t.Context())
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, t.TempDir())
	testutil.FailErr(t, "create session", err)

	h.Sessions.Manager.Verification.SetRevisionSource(func(context.Context, string) (string, string) {
		return "rev-1", "root-1"
	})

	script.Steps = []CitableStep{
		{Text: func(modelcall.CompletionRequest) string {
			// Settle after the request that this report answers.
			h.Sessions.Manager.Verification.RecordSourceRunTerminal(ctx, sess, sess.ID, "verify", tools.SourceRunCapture{
				CheckID: "chk-fail-1", Command: "go test ./...", Cwd: ".", IsCheck: true, ExitCode: 1,
				Verdict: wire.SourceVerdictFailed, SourceRevision: "rev-1", SourceRootDigest: "root-1",
			}, time.Now().UTC())
			return "The test suite failed on the current tree; keeping `[verify: blocked - example]` literal."
		}},
		{Text: func(modelcall.CompletionRequest) string {
			return "Checks now pass. Literal [verify: project - note] stays untouched."
		}},
	}

	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "Verify and report.",
	})
	testutil.FailErr(t, "start run", err)

	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Report status.")
	testutil.FailErr(t, "blocked prompt", err)

	// Durable workflow state MUST remain running in implement (not silently completed).
	afterFail, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get run after failure", err)
	if afterFail.Status != wire.WorkflowRunStatusRunning || afterFail.CurrentPhase != "implement" {
		t.Fatalf("durable run after blocked report = status=%s phase=%s, want running/implement", afterFail.Status, afterFail.CurrentPhase)
	}

	// Published report MUST be committed with literal [verify: ...] intact and host VerificationSummary.
	msgs, err := h.Sessions.Manager.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages after failure", err)
	var blockedReport *wire.Message
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].WorkflowRunID == run.ID && msgs[i].Role == wire.MessageRoleAssistant && msgs[i].Kind == wire.MessageKindCompletionReport {
			blockedReport = &msgs[i]
			break
		}
	}
	if blockedReport == nil {
		t.Fatalf("expected committed blocked completion report, got %d messages", len(msgs))
	}
	if !strings.Contains(blockedReport.Content, "`[verify: blocked - example]`") {
		t.Fatalf("quoted verify syntax was altered: %q", blockedReport.Content)
	}
	if blockedReport.CompletionReport == nil || blockedReport.CompletionReport.VerificationSummary == nil || len(blockedReport.CompletionReport.VerificationSummary.Attempts) == 0 {
		t.Fatalf("expected host-authored verification_summary on blocked report: %+v", blockedReport.CompletionReport)
	}

	// Resume: record a passing check on the same current source revision, advance, and complete.
	h.Sessions.Manager.Verification.RecordSourceRunTerminal(ctx, sess, sess.ID, "verify", tools.SourceRunCapture{
		CheckID: "chk-pass-2", Command: "go test ./...", Cwd: ".", IsCheck: true, ExitCode: 0,
		Verdict: wire.SourceVerdictPassed, SourceRevision: "rev-1", SourceRootDigest: "root-1",
	}, time.Now().UTC())
	_, err = h.Workflows.Manager.Phases.TryAutoAdvanceThroughCommittedGates(ctx, run.ID, len(manifest.Phases))
	testutil.FailErr(t, "advance after pass", err)

	afterPass, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get run after pass", err)
	if afterPass.CurrentPhase == "report" {
		_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Deliver final report.")
		testutil.FailErr(t, "final prompt", err)
	}

	finalRun, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get final run", err)
	if finalRun.Status != wire.WorkflowRunStatusComplete {
		t.Fatalf("final durable run status = %s (phase=%s), want complete", finalRun.Status, finalRun.CurrentPhase)
	}

	// Verify legacy grounding_json rows with "verification" deserialize cleanly.
	_, err = h.DB.ExecContext(ctx,
		`UPDATE messages SET grounding_json = ? WHERE id = ?`,
		`{"traced":true,"verification":{"method":"targeted","reason":"legacy row"}}`,
		blockedReport.ID,
	)
	testutil.FailErr(t, "seed legacy grounding_json", err)
	reloaded, err := h.Sessions.Manager.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "reload messages with legacy grounding_json", err)
	found := false
	for _, m := range reloaded {
		if m.ID == blockedReport.ID && m.Grounding != nil && m.Grounding.Traced {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("legacy grounding_json row did not reload cleanly")
	}
}
