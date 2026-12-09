package closeoutassembly

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBindReviewerVerdictEvidenceUsesEachReviewersLedger(t *testing.T) {
	reviewers := []guidance.ReviewerEvidence{
		{
			Agent:  "skeptic",
			LegIDs: []string{"leg-skeptic"},
			Ledgers: []evidence.Ledger{evidence.AssembleLedger([]evidence.Record{{
				Handle: "read#1", Kind: "read", Path: "auth/session.go",
			}})},
		},
		{
			Agent:  "web-researcher",
			LegIDs: []string{"leg-web"},
			Ledgers: []evidence.Ledger{evidence.AssembleLedger([]evidence.Record{{
				Handle: "web_search#1", Kind: "web_search", URL: "https://example.com/advisory",
			}})},
		},
	}
	union := evidence.AssembleLedger([]evidence.Record{
		{Handle: "leg-skeptic:read#1", Kind: "read", Path: "auth/session.go"},
		{Handle: "leg-web:web_search#1", Kind: "web_search", URL: "https://example.com/advisory"},
	})

	cited, urls, assembled := bindObservedReviewerVerdictEvidence(nil, nil, reviewers, union)
	if !assembled {
		t.Fatal("expected host assembly")
	}
	if len(cited) != 2 || cited[0].Handle != "leg-skeptic:read#1" || cited[1].Handle != "leg-web:web_search#1" {
		t.Fatalf("cited evidence = %+v", cited)
	}
	if len(urls) != 0 {
		t.Fatalf("URLs = %v want handles preferred", urls)
	}
}

func TestBindReviewerVerdictEvidencePreservesExplicitCitation(t *testing.T) {
	explicit := []api.CitationGroundingCitedEvidence{{Handle: "invented:read#99"}}
	reviewers := []guidance.ReviewerEvidence{{
		Agent:  "skeptic",
		LegIDs: []string{"leg-skeptic"},
		Ledgers: []evidence.Ledger{evidence.AssembleLedger([]evidence.Record{{
			Handle: "read#1", Kind: "read", Path: "auth/session.go",
		}})},
	}}

	cited, _, assembled := bindObservedReviewerVerdictEvidence(explicit, nil, reviewers, evidence.InitLedger())
	if !assembled || len(cited) != 2 {
		t.Fatalf("assembled/cited = %v/%+v", assembled, cited)
	}
	if cited[0].Handle != explicit[0].Handle {
		t.Fatalf("explicit citation was rewritten: %+v", cited)
	}
}

func TestBindReviewerVerdictEvidenceFallsBackToCoordinatorLedger(t *testing.T) {
	union := evidence.AssembleLedger([]evidence.Record{{Handle: "read#1", Kind: "read", Path: "main.go"}})
	cited, _, assembled := bindObservedReviewerVerdictEvidence(nil, nil, nil, union)
	if !assembled || len(cited) != 1 || cited[0].Handle != "read#1" {
		t.Fatalf("assembled/cited = %v/%+v", assembled, cited)
	}
}

type groundingEvidence struct {
	ledgers map[string]evidence.Ledger
	legs    []guidance.EvidenceLeg
	tasks   []api.WorkerTask
}

func (g groundingEvidence) LoadLedger(_ context.Context, sessionID string) (evidence.Ledger, error) {
	if ledger, ok := g.ledgers[sessionID]; ok {
		return ledger, nil
	}
	return evidence.InitLedger(), nil
}
func (g groundingEvidence) WorkerLegs(context.Context, string, time.Time) ([]guidance.EvidenceLeg, error) {
	return g.legs, nil
}
func (groundingEvidence) WatchMatches(context.Context, string, time.Time) ([]string, error) {
	return nil, nil
}
func (g groundingEvidence) Tasks(context.Context, string, time.Time) ([]api.WorkerTask, error) {
	return g.tasks, nil
}

// TestEvaluateVerdictGroundingBindsAnUncitedReviewersObservedEvidence: the
// skeptic's closeout citation is assembled first, which still leaves the critic
// uncited; the critic's observed evidence then grounds the verdict.
func TestEvaluateVerdictGroundingBindsAnUncitedReviewersObservedEvidence(t *testing.T) {
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-skeptic", ChildSessionID: "child-skeptic", AgentType: "skeptic", State: "complete",
		Report: workercompletion.WorkerCompletionReport{LegStatus: "complete", Brief: "Challenged the claims."},
	})
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "review this"},
		{Role: api.MessageRoleTool, WorkerSummary: &api.WorkerSummaryMeta{
			WorkerID: "job-skeptic", LegID: "leg-skeptic", ChildSessionID: "child-skeptic",
			AgentType: "skeptic", Status: api.WorkerSummaryStatusComplete, Envelope: envelope,
			Grounding: &api.CitationGrounding{Traced: true, CitedEvidence: []api.CitationGroundingCitedEvidence{{Handle: "read#1"}}},
		}},
	}
	completed := func(agent string) api.WorkerTask {
		return api.WorkerTask{
			ID: "job-" + agent, AgentType: agent, Status: api.WorkerStatusComplete, ParentSessionID: "parent",
			ChildSessionID: "child-" + agent, LegID: "leg-" + agent,
			Result: &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}},
		}
	}
	reader := groundingEvidence{
		ledgers: map[string]evidence.Ledger{
			"child-skeptic": evidence.AssembleLedger([]evidence.Record{{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "auth/session.go"}}),
			"child-critic":  evidence.AssembleLedger([]evidence.Record{{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "auth/token.go"}}),
		},
		legs: []guidance.EvidenceLeg{
			{ChildSessionID: "child-skeptic", LegID: "leg-skeptic"},
			{ChildSessionID: "child-critic", LegID: "leg-critic"},
		},
		tasks: []api.WorkerTask{completed("skeptic"), completed("critic")},
	}
	s := New(closeoutSession{msgs: history}, closeoutSession{msgs: history}, reader, closeoutRoots{t.TempDir()}, reader)

	eval, err := s.EvaluateVerdictGrounding(t.Context(), "parent", nil, nil, []string{"skeptic", "critic"})
	if err != nil {
		t.Fatalf("evaluate verdict grounding: %v", err)
	}
	if !eval.Code.IsZero() || eval.Grounding == nil {
		t.Fatalf("evaluation = %+v want accepted grounding", eval)
	}
	if !eval.Grounding.HostAssembled || eval.Grounding.Traced || eval.Grounding.HintCode != policycode.SubmitVerdictCitationsRequired.String() {
		t.Fatalf("grounding = %+v want untraced host assembly forced by %s", eval.Grounding, policycode.SubmitVerdictCitationsRequired)
	}
	handles := map[string]bool{}
	for _, item := range eval.Grounding.CitedEvidence {
		handles[item.Handle] = true
	}
	if !handles["leg-skeptic:read#1"] || !handles["leg-critic:read#1"] {
		t.Fatalf("cited evidence = %+v want both reviewers", eval.Grounding.CitedEvidence)
	}
}
