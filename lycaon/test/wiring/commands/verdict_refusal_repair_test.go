package commands

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func surveyVerdictRepairManifest() workflowdef.Manifest {
	return workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:                 "survey-verdict-repair",
		Version:            "1.0.0",
		Name:               "Survey Verdict Repair",
		CoordinatorProfile: "coordinator",
		Controls:           workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "claims",
				CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
				Gates:        []string{"evidence_passed:claims_ok"},
				Next:         "challenge",
				ReviewLoop: &workflowdef.ReviewLoopDef{
					EvidenceKey:   "claims_ok",
					IterationCap:  3,
					ClaimStatuses: map[string]workflowdef.ClaimClass{"claimed": workflowdef.ClaimHeld},
					VerdictSchema: map[string]string{
						"verdict":    "CLAIMED",
						"claims":     "claims",
						"set_asides": "set_asides",
					},
				},
			},
			{
				ID:           "challenge",
				Terminal:     true,
				CompleteWhen: "orchestration_complete",
			},
		},
	})
}

func startSurveyRepairRun(t *testing.T, s *commandProgramSession) *wire.WorkflowRun {
	t.Helper()
	runs := s.h.Workflows.Manager
	m := surveyVerdictRepairManifest()
	manifestKey := func(w workflowdef.Manifest) string { return w.ID + "@" + w.Version }
	if runs.Resolver.Overlay == nil {
		runs.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{manifestKey(m): m})
	} else {
		all := map[string]workflowdef.Manifest{manifestKey(m): m}
		for _, existing := range runs.Resolver.Overlay.List() {
			all[manifestKey(existing)] = existing
		}
		runs.Resolver.Overlay = workflowdef.NewRegistry(all)
	}
	run, err := runs.Starts.StartHuman(s.h.OwnerCtx(t, t.Context()), s.session, wire.StartWorkflowRunRequest{
		WorkflowID: m.ID, WorkflowVersion: m.Version,
	})
	testutil.FailErr(t, "start survey repair workflow", err)
	return run
}

func runCoordinatorSQL(t *testing.T, s *commandProgramSession, model *switchingModel, callID, sqlText string) string {
	t.Helper()
	model.LLMClient = llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{
			Pattern:      ".*",
			ToolCalls:    []llm.MockToolCall{{ID: callID, Name: toolcontract.ToolCommand, Args: map[string]any{"command": recordsScript(sqlText)}}},
			FollowUpText: "Done.",
		}},
	})
	testutil.FailErr(t, "prompt "+callID, s.prompt(t.Context()))
	return s.toolText(t)
}

// A survey-like run whose first verdict has one wrong status and one set-aside
// without groups: the chat reads both reasons (never empty), the recommended
// UPDATE verdicts SET verdict = json_set(...) repairs each, and the phase advances.
func TestSurveyVerdictRefusalsKeepTheirReasonAndRepairWithJSONSet(t *testing.T) {
	p := newProgramHost(t)
	model := &switchingModel{}
	s := p.withClient(t, model, wire.CreateSessionRequest{Posture: wire.SessionPostureOrchestrate}, "run")
	s.coordinates(t)
	run := startSurveyRepairRun(t, s)

	// 1. Submit a verdict with wrong status ("hardening") and a set-aside without groups.
	badVerdict, err := json.Marshal(map[string]any{
		"verdict": "CLAIMED",
		"claims": []map[string]any{{
			"id":        "c1",
			"title":     "Hardening item",
			"statement": "Local process can read token file.",
			"status":    "hardening",
		}},
		"set_asides": []map[string]any{{
			"reason": "test fixtures",
		}},
	})
	testutil.FailErr(t, "marshal bad verdict", err)
	insertSQL := "INSERT INTO verdicts(verdict) VALUES ('" + strings.ReplaceAll(string(badVerdict), "'", "''") + "');"
	first := runCoordinatorSQL(t, s, model, "verdict-1", insertSQL)
	if !strings.Contains(first, policycode.SubmitVerdictInvalid.String()) {
		t.Fatalf("first refusal missing %s:\n%s", policycode.SubmitVerdictInvalid, first)
	}
	for _, forbidden := range []string{"Cause: .", "The column `verdict` takes .", "Affected fields or stamped claims: ."} {
		if strings.Contains(first, forbidden) {
			t.Fatalf("first refusal rendered empty slot %q:\n%s", forbidden, first)
		}
	}
	for _, want := range []string{"hardening", "claimed", "status?: claimed", "need scan_group_ids, or scanner and paths"} {
		if !strings.Contains(first, want) {
			t.Errorf("first refusal missing %q:\n%s", want, first)
		}
	}

	// 2. Repair the claim status with json_set; the second refusal must name the set-aside fault.
	repairStatusSQL := "UPDATE verdicts SET verdict = json_set(verdict, '$.claims[0].status', 'claimed') WHERE outcome = 'open';"
	second := runCoordinatorSQL(t, s, model, "verdict-2", repairStatusSQL)
	if !strings.Contains(second, policycode.SubmitVerdictInvalid.String()) {
		t.Fatalf("second refusal missing %s:\n%s", policycode.SubmitVerdictInvalid, second)
	}
	if strings.Contains(second, "Cause: .") || !strings.Contains(second, "names no groups") {
		t.Fatalf("second refusal lost set-aside reason:\n%s", second)
	}

	// 3. Repair the set-aside with json_set + json_remove; the verdict is accepted and the phase advances.
	repairSetAsideSQL := "UPDATE verdicts SET verdict = json_set(verdict, '$.set_asides', json_remove(json_extract(verdict, '$.set_asides'), '$[0]')) WHERE outcome = 'open';"
	third := runCoordinatorSQL(t, s, model, "verdict-3", repairSetAsideSQL)
	if strings.Contains(third, policycode.SubmitVerdictInvalid.String()) || strings.Contains(third, policycode.CommandDatabaseStopped.String()) {
		t.Fatalf("third repair unexpectedly refused:\n%s", third)
	}

	got, err := s.h.Workflows.Manager.Store.Runs.Get(context.Background(), run.ID)
	testutil.FailErr(t, "read run after repair", err)
	if got.CurrentPhase != "challenge" {
		t.Fatalf("phase after repaired verdict = %q, want challenge (tool output: %s)", got.CurrentPhase, third)
	}
}

// A run paused as review_blocked goes on after the person resumes it, with the
// open verdict still present in verdicts to repair via UPDATE + json_set.
func TestPausedReviewBlockedRunResumesWithOpenVerdictToRepair(t *testing.T) {
	p := newProgramHost(t)
	model := &switchingModel{}
	s := p.withClient(t, model, wire.CreateSessionRequest{Posture: wire.SessionPostureOrchestrate}, "run")
	s.coordinates(t)
	run := startSurveyRepairRun(t, s)

	badVerdict, err := json.Marshal(map[string]any{
		"verdict": "CLAIMED",
		"claims": []map[string]any{{
			"id":        "c1",
			"title":     "Hardening item",
			"statement": "Local process can read token file.",
			"status":    "hardening",
		}},
		"set_asides": []any{},
	})
	testutil.FailErr(t, "marshal bad verdict", err)
	insertSQL := "INSERT INTO verdicts(verdict) VALUES ('" + strings.ReplaceAll(string(badVerdict), "'", "''") + "');"

	// Three repeated refusals pause the run with review_blocked.
	for i := range 3 {
		out := runCoordinatorSQL(t, s, model, "blocked-"+string(rune('1'+i)), insertSQL)
		if !strings.Contains(out, policycode.SubmitVerdictInvalid.String()) {
			t.Fatalf("attempt %d did not refuse as %s:\n%s", i+1, policycode.SubmitVerdictInvalid, out)
		}
	}
	paused, err := s.h.Workflows.Manager.Store.Runs.Get(t.Context(), run.ID)
	testutil.FailErr(t, "read paused run", err)
	if paused.Status != wire.WorkflowRunStatusPaused || paused.PauseReason != runstate.ReviewBlockedReason {
		t.Fatalf("run after 3 repeated refusals = status=%q reason=%q, want paused/%s", paused.Status, paused.PauseReason, runstate.ReviewBlockedReason)
	}

	// Person resumes the run.
	resumed, err := s.h.Workflows.Manager.Controls.Resume(s.h.OwnerCtx(t, t.Context()), run.ID)
	testutil.FailErr(t, "resume review_blocked run", err)
	if resumed.Status != wire.WorkflowRunStatusRunning || resumed.CurrentPhase != "claims" {
		t.Fatalf("resumed run = status=%q phase=%q, want running/claims", resumed.Status, resumed.CurrentPhase)
	}

	// The open verdict is still in verdicts and repairable via UPDATE + json_set.
	checkSQL := "SELECT id, outcome FROM verdicts WHERE outcome = 'open';"
	openRow := runCoordinatorSQL(t, s, model, "check-open", checkSQL)
	if !strings.Contains(openRow, "open") {
		t.Fatalf("open verdict missing after resume:\n%s", openRow)
	}

	repairSQL := "UPDATE verdicts SET verdict = json_set(verdict, '$.claims[0].status', 'claimed') WHERE outcome = 'open';"
	repaired := runCoordinatorSQL(t, s, model, "repair-after-resume", repairSQL)
	if strings.Contains(repaired, policycode.SubmitVerdictInvalid.String()) || strings.Contains(repaired, policycode.CommandDatabaseStopped.String()) {
		t.Fatalf("repair after resume unexpectedly refused:\n%s", repaired)
	}

	advanced, err := s.h.Workflows.Manager.Store.Runs.Get(t.Context(), run.ID)
	testutil.FailErr(t, "read run after resumed repair", err)
	if advanced.CurrentPhase != "challenge" {
		t.Fatalf("phase after resumed repair = %q, want challenge (tool output: %s)", advanced.CurrentPhase, repaired)
	}
}
