package guidance

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEnricherPreservesGuardResultsAndRendersRaisedBannersOnce(t *testing.T) {
	hints, err := LoadHintConfigStock()
	testutil.FailErr(t, "load stock guidance for guard and banner delivery", err)
	hints = hints.Clone()
	banner := policycode.ToolOutputTruncated
	entry := hints.HintCodes[banner.String()]
	entry.What = "{{ paintedwolf.job_id }}"
	hints.HintCodes[banner.String()] = entry
	enricher := NewToolOutputEnricher(hints, nil, nil)
	const body = `{"exit_code":1,"network_mode":"proxy_only","boundary_refusal":"subject"}`
	in := EnrichInput{SessionID: "s1", Session: &api.Session{ID: "s1"}, Tool: "command", Output: body}
	guards := 0
	for id, entry := range hints.HintCodes {
		if !strings.HasPrefix(entry.Emit, "guard:") {
			continue
		}
		code, ok := policycode.Resolve(id)
		if !ok {
			t.Fatalf("unresolved stock guard %q", id)
		}
		guards++
		in.Facts = ToolResultFacts{}.WithCode(code)
		out := enricher.Enrich(t.Context(), in)
		if out.Body != body || out.Facts.HostNote != "" || !out.Facts.HasCode(code) || out.Facts.RenderedCode(code) || out.ToolSpecificBannerApplied {
			t.Errorf("guard %q changed output or lost its unrendered status", id)
		}
	}
	if guards == 0 {
		t.Fatal("no stock guards selected")
	}

	const jobID = "job-49184"
	in.Facts = ToolResultFacts{}.WithFeedback(banner, map[string]any{"job_id": jobID}, nil)
	first := enricher.Enrich(t.Context(), in)
	if !first.ToolSpecificBannerApplied || !first.Facts.RenderedCode(banner) ||
		first.Body != body || !strings.Contains(first.Facts.HostNote, jobID) {
		t.Fatal("raised banner did not extend the original result and mark its fact")
	}
	in.Output, in.Facts = first.Body, first.Facts
	second := enricher.Enrich(t.Context(), in)
	if second.Facts.HostNote != first.Facts.HostNote || second.ToolSpecificBannerApplied || !second.Facts.RenderedCode(banner) {
		t.Fatal("re-enrichment duplicated the banner or lost its rendered state")
	}
}

func TestEnricher_ProgressBannerDedupHash(t *testing.T) {
	hints := &HintConfig{HintCodes: map[string]HintEntry{
		"SPEC_POSTURE_PROGRESS": {Message: "progress {{ paintedwolf.progress }} next {{ paintedwolf.next_action }}"},
	}}
	e := NewToolOutputEnricher(hints, nil, nil)
	in := EnrichInput{
		SessionID: "s1",
		Session:   &api.Session{ID: "s1", Posture: api.SessionPostureSpec},
		Tool:      "read",
		Output:    "ok",
		PlanProgress: PlanProgress{
			PhaseInferred:     1,
			PhaseInferredName: "stub",
			NextAction:        "write stub",
			ProgressChecklist: "[ ] Phase 1 — stub\n",
			ChecklistHash:     "h1",
		},
	}
	a := e.Enrich(t.Context(), in).Facts.HostNote
	b := e.Enrich(t.Context(), in).Facts.HostNote
	if !strings.Contains(a, "Code: SPEC_POSTURE_PROGRESS") {
		t.Fatalf("missing progress banner:\n%s", a)
	}
	if !strings.Contains(a, "next write stub") {
		t.Fatalf("missing rendered next action:\n%s", a)
	}
	if strings.Contains(b, "Code: SPEC_POSTURE_PROGRESS") {
		t.Fatalf("expected dedup omit progress banner:\n%s", b)
	}
}

func TestEnricher_WorkerChildSkipsCoordinatorBanners(t *testing.T) {
	hints := &HintConfig{HintCodes: map[string]HintEntry{
		"SPEC_POSTURE_PROGRESS": {Message: "progress {{ paintedwolf.progress }} next {{ paintedwolf.next_action }}"},
	}}
	e := NewToolOutputEnricher(hints, nil, nil)
	parent := "parent-1"
	out := e.Enrich(t.Context(), EnrichInput{
		SessionID: "child-1",
		Session:   &api.Session{ID: "child-1", ParentSessionID: parent, Posture: api.SessionPostureSpec},
		Tool:      "read",
		Output:    "ok",
		PlanProgress: PlanProgress{
			PhaseInferred:     1,
			PhaseInferredName: "stub",
			NextAction:        "write stub",
			ProgressChecklist: "[ ] Phase 1 — stub\n",
			ChecklistHash:     "h1",
		},
	}).Facts.HostNote
	if strings.Contains(out, "Code: SPEC_POSTURE_PROGRESS") {
		t.Fatalf("worker child should not get spec progress banner:\n%s", out)
	}
}

func TestEnricher_EmptyOutputNoBanners(t *testing.T) {
	hints := &HintConfig{HintCodes: map[string]HintEntry{
		policycode.ToolOutputTruncated.String(): {Emit: EmitBanner, What: "output truncated"},
		"SPEC_POSTURE_PROGRESS":                 {Message: "progress {{ paintedwolf.progress }}"},
	}}
	e := NewToolOutputEnricher(hints, nil, nil)
	facts := ToolResultFacts{}.WithCode(policycode.ToolOutputTruncated)
	for _, tc := range []struct {
		name   string
		output string
	}{
		{name: "empty", output: ""},
		{name: "whitespace", output: "   \n\t "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := EnrichInput{
				SessionID: "s1",
				Session:   &api.Session{ID: "s1", Posture: api.SessionPostureSpec},
				Tool:      "read",
				Output:    tc.output,
				Facts:     facts,
				PlanProgress: PlanProgress{
					PhaseInferred:     1,
					PhaseInferredName: "stub",
					NextAction:        "write stub",
					ProgressChecklist: "[ ] Phase 1 — stub\n",
					ChecklistHash:     "h1",
				},
			}
			got := e.Enrich(t.Context(), in)
			if got.Body != tc.output {
				t.Fatalf("output = %q, want unchanged %q", got.Body, tc.output)
			}
			if !reflect.DeepEqual(got.Facts, facts) {
				t.Fatalf("facts = %+v, want preserved %+v", got.Facts, facts)
			}
			if got.Facts.RenderedCode(policycode.ToolOutputTruncated) {
				t.Fatal("empty/whitespace output must not mark raised banner code as rendered")
			}
			if got.ToolSpecificBannerApplied {
				t.Fatal("empty/whitespace output must not report ToolSpecificBannerApplied")
			}
		})
	}
}

func TestEnricher_FeedbackPendingNoImperativeDup(t *testing.T) {
	hints := &HintConfig{HintCodes: map[string]HintEntry{}}
	e := NewToolOutputEnricher(hints, nil, nil)
	in := EnrichInput{
		SessionID: "s1",
		Session:   &api.Session{ID: "s1"},
		Tool:      "read",
		Args:      map[string]any{"_pending_feedback_line": "pending_feedback: phase `plan`"},
		Output:    "ok",
	}
	out := e.Enrich(t.Context(), in).Facts.HostNote
	if !strings.Contains(out, "pending_feedback: phase `plan`") {
		t.Fatalf("missing pending feedback line:\n%s", out)
	}
	// Repeat should not duplicate line.
	out2 := e.Enrich(t.Context(), in).Facts.HostNote
	if strings.Count(out2, "pending_feedback:") != 1 {
		t.Fatalf("expected no duplication:\n%s", out2)
	}
}

func TestEnricher_ReviewLoopTaskCompletes(t *testing.T) {
	catalog, err := feedback.LoadGateFeedbackCatalog()
	if err != nil {
		t.Fatalf("LoadGateFeedbackCatalog: %v", err)
	}
	hints := &HintConfig{HintCodes: map[string]HintEntry{
		"WORKFLOW_GATE_BLOCKED": {Message: "fallback blocked at {{ paintedwolf.phase }}"},
	}}
	e := NewToolOutputEnricher(hints, catalog, nil)
	got := e.Enrich(t.Context(), EnrichInput{
		SessionID: "s1",
		Session:   &api.Session{ID: "s1"},
		Tool:      "task",
		Output:    `{"agent_type":"skeptic","job_id":"job-1","status":"enqueued"}`,
		Workflow: feedback.WorkflowEvaluationContext{
			WorkflowID: "security-survey", CurrentPhase: "challenge",
			FailedLeaves: []string{"evidence_passed:survey_challenged"}, RunActive: true,
		},
	})
	if strings.Contains(got.Facts.HostNote, "Code: WORKFLOW_GATE_BLOCKED") {
		t.Fatalf("unexpected WORKFLOW_GATE_BLOCKED:\n%s", got.Facts.HostNote)
	}
	if got.Facts.Resolution() != api.ToolResultOutcomeCompleted {
		t.Fatalf("resolution = %q want completed", got.Facts.Resolution())
	}
}

func TestEnricher_HostHITLToolCompletes(t *testing.T) {
	catalog, err := feedback.LoadGateFeedbackCatalog()
	if err != nil {
		t.Fatalf("LoadGateFeedbackCatalog: %v", err)
	}
	hints := &HintConfig{HintCodes: map[string]HintEntry{
		"WORKFLOW_GATE_BLOCKED": {Message: "fallback blocked at {{ paintedwolf.phase }}"},
	}}
	e := NewToolOutputEnricher(hints, catalog, nil)
	out := e.Enrich(t.Context(), EnrichInput{
		SessionID: "s1",
		Session:   &api.Session{ID: "s1", Posture: api.SessionPostureSpec},
		Tool:      "write",
		Output:    "ok",
		Workflow: feedback.WorkflowEvaluationContext{
			WorkflowID: "plan", CurrentPhase: "approve", FailedLeaves: []string{"human_approval"}, RunActive: true,
		},
	}).Facts.HostNote
	if strings.Contains(out, "Code: WORKFLOW_GATE_BLOCKED") {
		t.Fatalf("unexpected WORKFLOW_GATE_BLOCKED:\n%s", out)
	}
	if strings.Contains(out, "blocked=human_approval") {
		t.Fatalf("unexpected blocked=human_approval:\n%s", out)
	}
}

func TestEnricher_WorkflowAdvanceBlocksOnHumanApproval(t *testing.T) {
	catalog, err := feedback.LoadGateFeedbackCatalog()
	if err != nil {
		t.Fatalf("LoadGateFeedbackCatalog: %v", err)
	}
	hints := &HintConfig{HintCodes: map[string]HintEntry{
		"WORKFLOW_GATE_BLOCKED": {Message: "fallback blocked at {{ paintedwolf.phase }}"},
	}}
	e := NewToolOutputEnricher(hints, catalog, nil)
	got := e.Enrich(t.Context(), EnrichInput{
		SessionID: "s1",
		Session:   &api.Session{ID: "s1", Posture: api.SessionPostureSpec},
		Tool:      "workflow_advance",
		Output:    "ok",
		Workflow: feedback.WorkflowEvaluationContext{
			WorkflowID: "plan", CurrentPhase: "approve", FailedLeaves: []string{"human_approval"}, RunActive: true,
		},
	})
	out := got.Facts.HostNote
	if !strings.Contains(out, "Progress: phase=approve; blocked=human_approval") {
		t.Fatalf("missing workflow progress line:\n%s", out)
	}
	if !strings.Contains(out, "Gate blocked: human_approval") {
		t.Fatalf("missing structured gate feedback:\n%s", out)
	}
	if !strings.Contains(out, "To satisfy:") {
		t.Fatalf("missing satisfy steps:\n%s", out)
	}
	if !strings.Contains(out, "Code: WORKFLOW_GATE_BLOCKED") {
		t.Fatalf("missing gate blocked banner code:\n%s", out)
	}
	if got.Facts.Resolution() != api.ToolResultOutcomeRejected {
		t.Fatalf("resolution = %q want rejected", got.Facts.Resolution())
	}
}

func TestEnricher_FanoutPlannedSurveyToolsComplete(t *testing.T) {
	catalog, err := feedback.LoadGateFeedbackCatalog()
	if err != nil {
		t.Fatalf("LoadGateFeedbackCatalog: %v", err)
	}
	hints := &HintConfig{HintCodes: map[string]HintEntry{
		"WORKFLOW_GATE_BLOCKED": {Message: "fallback blocked at {{ paintedwolf.phase }}"},
	}}
	e := NewToolOutputEnricher(hints, catalog, nil)
	for _, tool := range []string{"command", "source_history"} {
		got := e.Enrich(t.Context(), EnrichInput{
			SessionID: "s1",
			Session:   &api.Session{ID: "s1"},
			Tool:      tool,
			Output:    `{"ok":true,"completeness":"complete"}`,
			Workflow: feedback.WorkflowEvaluationContext{
				WorkflowID: "recon-pack", CurrentPhase: "plan",
				FailedLeaves: []string{"fanout_planned"}, RunActive: true,
			},
		})
		if !strings.Contains(got.Facts.HostNote, "Code: WORKFLOW_GATE_BLOCKED") {
			t.Fatalf("%s: missing gate banner:\n%s", tool, got.Facts.HostNote)
		}
		if got.Facts.Resolution() != api.ToolResultOutcomeCompleted {
			t.Fatalf("%s: resolution = %q want completed", tool, got.Facts.Resolution())
		}
	}
}

func TestEnricher_WorkflowGateStructuredFeedback(t *testing.T) {
	catalog, err := feedback.LoadGateFeedbackCatalog()
	if err != nil {
		t.Fatalf("LoadGateFeedbackCatalog: %v", err)
	}
	hints := &HintConfig{HintCodes: map[string]HintEntry{
		"WORKFLOW_GATE_BLOCKED": {Message: "fallback blocked at {{ paintedwolf.phase }}"},
	}}
	e := NewToolOutputEnricher(hints, catalog, nil)
	got := e.Enrich(t.Context(), EnrichInput{
		SessionID: "s1",
		Session:   &api.Session{ID: "s1", Posture: api.SessionPostureSpec},
		Tool:      "write",
		Output:    "ok",
		Workflow: feedback.WorkflowEvaluationContext{
			WorkflowID: "plan", CurrentPhase: "expand", FailedLeaves: []string{"plan_stub_valid"}, RunActive: true,
		},
	})
	out := got.Facts.HostNote
	if !strings.Contains(out, "Progress: phase=expand; blocked=plan_stub_valid") {
		t.Fatalf("missing workflow progress line:\n%s", out)
	}
	if !strings.Contains(out, "Gate blocked: plan_stub_valid") {
		t.Fatalf("missing structured gate feedback:\n%s", out)
	}
	if !strings.Contains(out, "To satisfy:") {
		t.Fatalf("missing satisfy steps:\n%s", out)
	}
	if !strings.Contains(out, "Code: WORKFLOW_GATE_BLOCKED") {
		t.Fatalf("missing gate blocked banner code:\n%s", out)
	}
	if got.Facts.Resolution() != api.ToolResultOutcomeCompleted {
		t.Fatalf("resolution = %q want completed", got.Facts.Resolution())
	}
}

func TestEnricher_WorkflowPhaseExitRequired(t *testing.T) {
	hints := &HintConfig{HintCodes: map[string]HintEntry{
		"WORKFLOW_PHASE_EXIT_REQUIRED": {Message: "phase {{ paintedwolf.phase }} — call workflow_advance now"},
	}}
	e := NewToolOutputEnricher(hints, nil, nil)
	out := e.Enrich(t.Context(), EnrichInput{
		SessionID: "s1",
		Session:   &api.Session{ID: "s1", Posture: api.SessionPostureSpec},
		Tool:      "read",
		Args:      map[string]any{"path": "blueprint.md"},
		Output:    `{"mode":"outline","total_lines":2500,"survey_recommended":true}`,
		Workflow: feedback.WorkflowEvaluationContext{
			WorkflowID:         "example",
			CurrentPhase:       "intake",
			RunActive:          true,
			AdvanceWhenGateMet: "coordinator",
			CurrentGatesKnown:  true,
			CurrentGatesPassed: true,
			PhaseExitKind:      "proof",
		},
	}).Facts.HostNote
	if !strings.Contains(out, "Code: WORKFLOW_PHASE_EXIT_REQUIRED") ||
		!strings.Contains(out, "workflow_advance") {
		t.Fatalf("missing phase-exit recovery:\n%s", out)
	}
}

func TestEnricherProgressChangesWithUnchangedChecklist(t *testing.T) {
	e := NewToolOutputEnricher(&HintConfig{HintCodes: map[string]HintEntry{"SPEC_POSTURE_PROGRESS": {Message: "{{ paintedwolf.phase }} {{ paintedwolf.next_action }}"}}}, nil, nil)
	in := EnrichInput{SessionID: "s1", Session: &api.Session{ID: "s1", Posture: api.SessionPostureSpec}, Tool: "read", Output: "ok", PlanProgress: PlanProgress{ChecklistHash: "same", PhaseInferred: 1, NextAction: "review"}}
	e.Enrich(t.Context(), in)
	in.PlanProgress.PhaseInferred = 2
	in.PlanProgress.NextAction = "approve"
	if out := e.Enrich(t.Context(), in); !strings.Contains(out.Facts.HostNote, "Code: SPEC_POSTURE_PROGRESS") {
		t.Fatalf("changed planning state suppressed: %+v", out)
	}
}

func TestEnricherBannerKeepsTunedRecovery(t *testing.T) {
	e := NewToolOutputEnricher(&HintConfig{HintCodes: map[string]HintEntry{"FIXTURE": {What: "state", Cause: "cause", Why: "reason", Fix: "recover {{ paintedwolf.actual }}", Instead: "next"}}}, nil, nil)
	text := e.bannerMessage(context.Background(), "FIXTURE", map[string]any{"actual": "field"})
	for _, want := range []string{"state", "cause", "reason", "recover field", "next"} {
		if !strings.Contains(text, want) {
			t.Fatalf("lost %q: %s", want, text)
		}
	}
}
