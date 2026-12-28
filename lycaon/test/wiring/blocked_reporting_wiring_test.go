package wiring

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Covers decisions/599 + decisions/604 end-to-end:
//  1. A single current settled check failure permits a plain blocked report in an
//     earlier workflow phase without [verify: ...], publishing the report and
//     keeping the durable workflow run active and resumable in that phase.
//  2. Resuming with a passing check on the current source advances to the report
//     phase and completes the durable workflow run.
//  3. Literal [verify: ...] text (bare and inline code) survives untouched in
//     stored answers.
//  4. Legacy grounding_json rows carrying "verification" deserialize cleanly.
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
	script := &CitableScriptLLM{
		Steps: []CitableStep{
			{Text: func(modelcall.CompletionRequest) string {
				return "The test suite failed on the current tree; keeping `[verify: blocked - example]` literal."
			}},
			{Text: func(modelcall.CompletionRequest) string {
				return "Checks now pass. Literal [verify: project - note] stays untouched."
			}},
		},
	}
	h := BuildForTest(t, WithLLMClient(script), WithManifestRegistry(map[string]workflowdef.Manifest{
		manifest.ID + "@" + manifest.Version: manifest,
	}))
	ctx := h.OwnerCtx(t, t.Context())
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, t.TempDir())
	testutil.FailErr(t, "create session", err)

	h.Sessions.Manager.Verification.SetRevisionSource(func(context.Context, string) (string, string) {
		return "rev-1", "root-1"
	})

	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "Verify and report.",
	})
	testutil.FailErr(t, "start run", err)

	// Record ONE settled failure on the current source revision.
	h.Sessions.Manager.Verification.RecordSourceRunTerminal(ctx, sess, sess.ID, "verify", tools.SourceRunCapture{
		CheckID: "chk-fail-1", Command: "go test ./...", Cwd: ".", IsCheck: true, ExitCode: 1,
		Verdict: wire.SourceVerdictFailed, SourceRevision: "rev-1", SourceRootDigest: "root-1",
	}, time.Now().UTC().Add(time.Second))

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
		if msgs[i].Role == wire.MessageRoleAssistant && msgs[i].Kind == wire.MessageKindCompletionReport {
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
	}, time.Now().UTC().Add(2*time.Second))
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
