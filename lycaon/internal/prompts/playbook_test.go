package prompts_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

func loadTestPlaybookMatcher(t *testing.T) *prompts.PlaybookMatcher {
	t.Helper()
	contract, err := prompts.LoadPersonaContract()
	testutil.FailErr(t, "prompts.LoadPersonaContract failed", err)
	m, err := prompts.LoadPlaybookMatcherEffective(contract)
	testutil.FailErr(t, "prompts.LoadPlaybookMatcherEffective failed", err)
	return m
}

func TestMatchForAgent(t *testing.T) {
	m := loadTestPlaybookMatcher(t)
	got, err := m.MatchForAgent("implementer", "pipeline", "implement")
	testutil.FailErr(t, "m.MatchForAgent failed", err)
	if len(got) == 0 {
		t.Fatal("expected checklist items")
	}
}

func TestPlanReviewerPlaybooksMatchReviewPhase(t *testing.T) {
	m := loadTestPlaybookMatcher(t)
	fallback, err := m.MatchPlaybook(nil, "plan", "review")
	testutil.FailErr(t, "MatchPlaybook fallback", err)
	if len(fallback) == 0 {
		t.Fatal("expected fallback checklist items")
	}

	for _, tc := range []struct {
		agent       string
		matchPhases []string
		unmatchedPh string
	}{
		{agent: "plan-reviewer", matchPhases: []string{"review", "review_test"}, unmatchedPh: "research"},
		{agent: "plan-reviewer-alt", matchPhases: []string{"review", "review_test", "debate"}, unmatchedPh: "research"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			for _, phase := range tc.matchPhases {
				got, err := m.MatchForAgent(tc.agent, "plan", phase)
				testutil.FailErr(t, "MatchForAgent "+phase, err)
				if len(got) <= len(fallback) || !slices.Equal(got[:len(fallback)], fallback) {
					t.Fatalf("%s in phase %q did not merge review addenda beyond fallback: got=%v fallback=%v", tc.agent, phase, got, fallback)
				}
			}
			other, err := m.MatchForAgent(tc.agent, "plan", tc.unmatchedPh)
			testutil.FailErr(t, "MatchForAgent "+tc.unmatchedPh, err)
			if !slices.Equal(other, fallback) {
				t.Fatalf("%s in phase %q should stay at fallback only: got=%v want=%v", tc.agent, tc.unmatchedPh, other, fallback)
			}
		})
	}
}

func TestPlaybookPhaseSelectionAndPrecedenceAcrossTopologies(t *testing.T) {
	m := loadTestPlaybookMatcher(t)
	match := func(ids []string, topology, phase string) []string {
		t.Helper()
		rows, err := m.MatchPlaybook(ids, topology, phase)
		testutil.FailErr(t, "match playbooks", err)
		return rows
	}
	base := match(nil, "pipeline", "implement")
	withPhase := match([]string{"implement-addenda"}, "pipeline", "implement")
	if len(base) == 0 || len(withPhase) <= len(base) || !slices.Equal(withPhase[:len(base)], base) {
		t.Fatal("expected the fallback first, followed by distinct implementation entries")
	}
	for _, topology := range []string{"pipeline", "default-pipeline", "debate", "custom", ""} {
		for _, ids := range [][]string{
			{"worker-leg-default", "implement-addenda"},
			{"implement-addenda", "worker-leg-default", "implement-addenda"},
		} {
			if !slices.Equal(match(ids, topology, "implement"), withPhase) {
				t.Errorf("topology %q changed phase selection or precedence for %q", topology, ids)
			}
			if !slices.Equal(match(ids, topology, "other-phase"), base) {
				t.Errorf("topology %q applied an unrelated phase for %q", topology, ids)
			}
		}
	}
}

func TestPersonaContractWorkerAgents(t *testing.T) {
	contract, err := prompts.LoadPersonaContract()
	testutil.FailErr(t, "prompts.LoadPersonaContract failed", err)
	ids := contract.WorkerAgentIDs()
	if len(ids) == 0 {
		t.Fatal("expected worker agent ids")
	}
	if !contract.IsWorkerAgent("implementer") {
		t.Fatal("implementer should be worker")
	}
	if contract.IsWorkerAgent("coordinator") {
		t.Fatal("coordinator should not be worker")
	}
}

func TestPlaybookLoadRejectsDuplicateID(t *testing.T) {
	dir := t.TempDir()
	writePlaybook(t, dir, "a.yaml", "id: dup\nfallback: true\nchecklist: [x]\ntriggers:\n  topology_patterns: ['*']\n  phase_ids: ['*']\n")
	writePlaybook(t, dir, "b.yaml", "id: dup\nchecklist: [y]\ntriggers:\n  topology_patterns: ['*']\n  phase_ids: ['*']\n")
	_, err := prompts.LoadPlaybookMatcher(dir, nil)
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("err = %v", err)
	}
}

func writePlaybook(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
}
