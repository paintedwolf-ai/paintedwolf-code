package closeoutassembly

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func readySynthesisState() surface.ImplementSessionState {
	return surface.ImplementSessionState{WrapupGatesLoaded: true, BatchReadyForSynthesis: true}
}

type observedSourceChecks struct {
	summary *api.CompletionReportVerificationSummary
}

func (s observedSourceChecks) AssemblyVerificationSummary(context.Context, *api.Session, []api.Message) *api.CompletionReportVerificationSummary {
	return s.summary
}

func TestSynthesisAssemblyProjectsHistoricalChecksWithoutChecklist(t *testing.T) {
	registry, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load OAR bindings", err)
	previous := anchor.DefaultRegistry()
	anchor.SetDefaultRegistry(registry)
	t.Cleanup(func() { anchor.SetDefaultRegistry(previous) })
	s := New(closeoutSession{}, closeoutSession{}, closeoutSession{}, nil, nil)
	s.SetPrompts(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: filepath.Join(testutil.CheckoutRoot(t), "lycaon")}))
	for _, match := range api.AllVerificationSourceMatchValues() {
		t.Run(string(match), func(t *testing.T) {
			s.SetSourceVerification(observedSourceChecks{&api.CompletionReportVerificationSummary{
				Attempts: []api.CompletionReportVerificationAttempt{{
					CheckRef:        "call-1",
					DisplayName:     "go test ./parser",
					RunDisposition:  "observation",
					ExecutionState:  "executed",
					ObservedVerdict: "passed",
					SourceMatch:     match,
					Coverage:        "undeclared",
					PriorUserIntent: true,
				}},
			}})
			got, obs := s.SynthesisEvidenceForAssembly(t.Context(), &api.Session{ID: "parent"}, "implement_investigate", readySynthesisState())
			if obs == nil || obs.VerificationSummary == nil || len(obs.VerificationSummary.Attempts) != 1 {
				t.Fatalf("assembled OAR projection lacked typed observations: %+v", obs)
			}
			att := obs.VerificationSummary.Attempts[0]
			if att.DisplayName != "go test ./parser" || att.ObservedVerdict != api.VerificationObservedVerdictPassed || att.SourceMatch != match || !att.PriorUserIntent || att.Coverage != api.VerificationCoverageUndeclared {
				t.Fatalf("assembled typed observation mismatch: %+v", att)
			}
			for _, want := range []string{`"display_name":"go test ./parser"`, `"observed_verdict":"passed"`, `"source_match":"` + string(match) + `"`, `"prior_user_intent":true`, `"coverage":"undeclared"`} {
				if !strings.Contains(got, want) {
					t.Fatalf("assembled OAR projection lacks %q: %s", want, got)
				}
			}
			for _, hidden := range []string{"internal-source-hash", "internal-root-hash", `"recorded_source_revision"`, `"recorded_root_digest"`} {
				if strings.Contains(got, hidden) {
					t.Fatalf("assembled OAR projection exposed internal identity %q: %s", hidden, got)
				}
			}
		})
	}
	s.SetSourceVerification(observedSourceChecks{})
	if got, obs := s.SynthesisEvidenceForAssembly(t.Context(), &api.Session{ID: "parent"}, "implement_investigate", readySynthesisState()); got != "" || obs != nil {
		t.Fatalf("no recorded checks emitted standing guidance: %s obs=%+v", got, obs)
	}
}

type retainedScaffold struct{}

func (retainedScaffold) CurrentPhase(context.Context, string) (string, error) { return "work", nil }
func (retainedScaffold) ScaffoldVarsForSession(context.Context, string) (map[string]any, error) {
	return map[string]any{"evidence_digest": " Retained grounded summary. "}, nil
}

type forbiddenEmptyCuration struct{ t *testing.T }

func (c forbiddenEmptyCuration) Curate(context.Context, evidence.Ledger, llm.CurationFocus, int) (llm.CurationResult, error) {
	c.t.Error("curator invoked without source messages")
	return llm.CurationResult{}, errors.New("no evidence")
}

func TestSynthesisAssemblyPreservesRetainedDigestWhenTranscriptIsEmpty(t *testing.T) {
	s := New(closeoutSession{}, closeoutSession{}, closeoutSession{}, nil, nil)
	s.SetWorkflow(&WorkflowDomains{Policy: retainedScaffold{}})
	s.SetSynthesisCurator(forbiddenEmptyCuration{t})
	got, obs := s.SynthesisEvidenceForAssembly(t.Context(), &api.Session{ID: "parent"}, "implement_synthesis", readySynthesisState())
	if got != "Retained grounded summary." || obs != nil {
		t.Fatalf("fallback evidence=%q obs=%+v", got, obs)
	}
	if got, obs = s.SynthesisEvidenceForAssembly(t.Context(), &api.Session{ID: "child", ParentSessionID: "parent"}, "implement_synthesis", readySynthesisState()); got != "" || obs != nil {
		t.Fatalf("coordinator digest leaked into worker: %q obs=%+v", got, obs)
	}
}

func TestExecutionObservationsKeepChecklistSeparateFromSourceProof(t *testing.T) {
	checklist := func() api.Message {
		return api.Message{
			Role: api.MessageRoleTool,
			ToolResult: &api.ToolResult{
				Tool:           "command",
				Outcome:        "completed",
				RecordsChanged: []string{string(recordrelations.Plan)},
			},
		}
	}
	snap := &progress.Snapshot{Rows: []progress.Row{{ID: "p1", State: progress.ProgressStateDone, Label: "Tests pass"}}}
	messages := []api.Message{checklist(), {Role: api.MessageRoleUser, Content: "new request"}, checklist(), {Role: api.MessageRoleAssistant, Content: "Verified"}}
	summary := &api.CompletionReportVerificationSummary{Attempts: []api.CompletionReportVerificationAttempt{{CheckRef: "call-1", DisplayName: "go test", RunDisposition: "observation", ExecutionState: "executed", ObservedVerdict: "passed", SourceMatch: api.VerificationSourceMatchDifferentSource, Coverage: "undeclared", PriorUserIntent: true}}}
	obs, raw := executionObservationPayload(messages, summary, snap)
	var out modelcall.CloseoutObservations
	testutil.FailErr(t, "decode observations", json.Unmarshal([]byte(raw), &out))
	if obs == nil || !strings.Contains(obs.ModelChecklist, "Tests pass") || obs.VerificationSummary.Attempts[0].SourceMatch != api.VerificationSourceMatchDifferentSource {
		t.Fatalf("typed observations overrode source facts: %+v", obs)
	}
	if !strings.Contains(out.ModelChecklist, "Tests pass") || out.VerificationSummary.Attempts[0].SourceMatch != api.VerificationSourceMatchDifferentSource {
		t.Fatalf("checklist overrode source facts: %+v", out)
	}
	if nilObs, got := executionObservationPayload(messages, nil, snap); nilObs != nil || got != "" {
		t.Fatalf("checklist invented execution evidence: %+v %s", nilObs, got)
	}
	messages = append(messages, api.Message{Role: api.MessageRoleUser, Content: "another task"})
	laterObs, laterRaw := executionObservationPayload(messages, summary, snap)
	var later modelcall.CloseoutObservations
	testutil.FailErr(t, "decode fresh later observations", json.Unmarshal([]byte(laterRaw), &later))
	if laterObs == nil || laterObs.ModelChecklist != "" || !laterObs.VerificationSummary.Attempts[0].PriorUserIntent {
		t.Fatalf("typed observations lost historical distinction: %+v", laterObs)
	}
	if later.ModelChecklist != "" || !later.VerificationSummary.Attempts[0].PriorUserIntent {
		t.Fatalf("lost historical distinction: %+v", later)
	}
}
