package closeoutassembly

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/toolreach"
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

func TestVerdictGroundingScopesUncreditedRecordReasonAndReach(t *testing.T) {
	const sessID = "verdict-uncredited-scope"
	const citedQuery = `SELECT message_id, body FROM messages WHERE message_id = 'm1'`
	evidence.ClearUncreditedRecords(sessID)
	t.Cleanup(func() { evidence.ClearUncreditedRecords(sessID) })
	evidence.RecordUncreditedRecord(sessID, evidence.UncreditedRecordEntry{
		Relation:     "messages",
		EvidenceKind: "recall",
		Reason:       "transformed",
		RecordID:     "m1",
		Database:     `"$db/records.db"`,
		Query:        citedQuery,
		ProgramID:    "prog-1",
		Turn:         1,
	})
	evidence.BindUncreditedCommandHandle(sessID, "prog-1", "command#1")

	basePrograms := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	authCtx := toolreach.WithRequest(context.Background(), toolreach.Offered([]string{"command"}).WithProgramTable(basePrograms.WithRecordRelations(func(string, string) bool { return true })))
	narrowedCtx := toolreach.WithRequest(context.Background(), toolreach.Offered([]string{"command"}).WithProgramTable(
		basePrograms.WithRecordRelations(func(rel, _ string) bool { return rel != "messages" }),
	))
	visibleRoots := map[string]bool{"root-a": true}

	eval := guidance.VerdictGroundingEval{
		Code:             policycode.SubmitVerdictCitationUngrounded,
		UngroundedSample: []string{"command#1"},
	}
	attachVerdictUncredited(authCtx, sessID, 1, visibleRoots, &eval)
	if eval.Uncredited.Reason != "transformed" || eval.Uncredited.Query != citedQuery {
		t.Fatalf("authorized verdict eval = %+v want transformed + citedQuery", eval)
	}

	narrowed := guidance.VerdictGroundingEval{
		Code:             policycode.SubmitVerdictCitationUngrounded,
		UngroundedSample: []string{"command#1"},
	}
	attachVerdictUncredited(narrowedCtx, sessID, 1, visibleRoots, &narrowed)
	if narrowed.Uncredited.Reason != "transformed" || narrowed.Uncredited.Query != "" {
		t.Fatalf("narrowed verdict eval = %+v want empty query", narrowed)
	}

	for _, h := range []string{"command#999999", "recall#99", "read#9"} {
		unrelated := guidance.VerdictGroundingEval{
			Code:             policycode.SubmitVerdictCitationUngrounded,
			UngroundedSample: []string{h},
		}
		attachVerdictUncredited(authCtx, sessID, 1, visibleRoots, &unrelated)
		if unrelated.Uncredited.Reason != "" || unrelated.Uncredited.Query != "" {
			t.Fatalf("unrelated %s verdict eval = %+v want omitted", h, unrelated)
		}
	}

	laterTurn := guidance.VerdictGroundingEval{
		Code:             policycode.SubmitVerdictCitationUngrounded,
		UngroundedSample: []string{"command#1"},
	}
	attachVerdictUncredited(authCtx, sessID, 2, visibleRoots, &laterTurn)
	if laterTurn.Uncredited.Reason != "" || laterTurn.Uncredited.Query != "" {
		t.Fatalf("later turn verdict eval = %+v want omitted", laterTurn)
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

// TestEvaluateVerdictGroundingBindsReviewerEvidence: with the skeptic's
// closeout citation assembled and the critic owing a review it never completed,
// the critic stays uncited; with no closeout citation, both reviewers' observed
// evidence grounds the verdict as an untraced host assembly.
func TestEvaluateVerdictGroundingBindsReviewerEvidence(t *testing.T) {
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-skeptic", ChildSessionID: "child-skeptic", AgentType: "skeptic", State: "complete",
		Report: workercompletion.WorkerCompletionReport{LegStatus: "complete", Brief: "Challenged the claims."},
	})
	request := api.Message{Role: api.MessageRoleUser, Content: "review this"}
	skepticCloseout := api.Message{Role: api.MessageRoleTool, WorkerSummary: &api.WorkerSummaryMeta{
		WorkerID: "job-skeptic", LegID: "leg-skeptic", ChildSessionID: "child-skeptic",
		AgentType: "skeptic", Status: api.WorkerSummaryStatusComplete, Envelope: envelope,
		Grounding: &api.CitationGrounding{Traced: true, CitedEvidence: []api.CitationGroundingCitedEvidence{{Handle: "read#1"}}},
	}}
	completed := func(agent string) api.WorkerTask {
		return api.WorkerTask{
			ID: "job-" + agent, AgentType: agent, Status: api.WorkerStatusComplete, ParentSessionID: "parent",
			ChildSessionID: "child-" + agent, LegID: "leg-" + agent,
			Result: &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}},
		}
	}
	reader := func(tasks ...api.WorkerTask) groundingEvidence {
		return groundingEvidence{
			ledgers: map[string]evidence.Ledger{
				"child-skeptic": evidence.AssembleLedger([]evidence.Record{{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "auth/session.go"}}),
				"child-critic":  evidence.AssembleLedger([]evidence.Record{{Handle: "read#2", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "auth/token.go"}}),
			},
			legs: []guidance.EvidenceLeg{
				{ChildSessionID: "child-skeptic", LegID: "leg-skeptic"},
				{ChildSessionID: "child-critic", LegID: "leg-critic"},
			},
			tasks: tasks,
		}
	}
	evaluate := func(history []api.Message, ev groundingEvidence) guidance.VerdictGroundingEval {
		s := New(closeoutSession{msgs: history}, closeoutSession{msgs: history}, ev, closeoutRoots{t.TempDir()}, ev)
		eval, err := s.EvaluateVerdictGrounding(t.Context(), "parent", nil, nil, []string{"skeptic", "critic"})
		if err != nil {
			t.Fatalf("evaluate verdict grounding: %v", err)
		}
		return eval
	}

	uncited := evaluate([]api.Message{request, skepticCloseout}, reader(completed("skeptic")))
	if uncited.Code != policycode.SubmitVerdictReviewerUncited || len(uncited.UncitedReviewers) != 1 || uncited.UncitedReviewers[0] != "critic" {
		t.Fatalf("evaluation = %+v want the critic uncited", uncited)
	}

	observed := evaluate([]api.Message{request}, reader(completed("skeptic"), completed("critic")))
	if !observed.Code.IsZero() || observed.Grounding == nil {
		t.Fatalf("evaluation = %+v want accepted grounding", observed)
	}
	if !observed.Grounding.HostAssembled || observed.Grounding.Traced || observed.Grounding.HintCode != policycode.SubmitVerdictCitationsRequired.String() {
		t.Fatalf("grounding = %+v want untraced host assembly forced by %s", observed.Grounding, policycode.SubmitVerdictCitationsRequired)
	}
}

func TestEvaluateVerdictGroundingAttachesUncreditedReasonForWrongExcerpt(t *testing.T) {
	const sessID = "verdict-uncredited-excerpt"
	const directQuery = `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages"`
	evidence.ClearUncreditedRecords(sessID)
	t.Cleanup(func() { evidence.ClearUncreditedRecords(sessID) })
	evidence.RecordUncreditedRecord(sessID, evidence.UncreditedRecordEntry{
		Relation:     "messages",
		EvidenceKind: "recall",
		Reason:       "transformed",
		Database:     `"$db/records.db"`,
		Query:        directQuery,
		ProgramID:    "prog-1",
		Turn:         1,
	})
	evidence.BindUncreditedCommandHandle(sessID, "prog-1", "command#1")

	basePrograms := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	authCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithProgramTable(
		basePrograms.WithRecordRelations(func(string, string) bool { return true }),
	))
	narrowedCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithProgramTable(
		basePrograms.WithRecordRelations(func(rel, _ string) bool { return rel != "messages" }),
	))

	history := []api.Message{{Role: api.MessageRoleUser, Content: "verify messages"}}
	ev := groundingEvidence{
		ledgers: map[string]evidence.Ledger{
			sessID: evidence.AssembleLedger([]evidence.Record{{
				Handle: "command#1", Kind: "command", Body: []string{"actual output line"},
			}}),
		},
	}
	svc := New(closeoutSession{msgs: history}, closeoutSession{msgs: history}, ev, closeoutRoots{t.TempDir()}, ev)

	// A citation with a non-matching excerpt formats UngroundedSample with the excerpt appended;
	// EvaluateVerdictGrounding must still attach the uncredited reason and permitted query.
	badExcerpt := []api.CitationGroundingCitedEvidence{{Handle: "command#1", Excerpt: "nonmatching excerpt"}}
	eval, err := svc.EvaluateVerdictGrounding(authCtx, sessID, badExcerpt, nil, nil)
	if err != nil {
		t.Fatalf("EvaluateVerdictGrounding(auth): %v", err)
	}
	if eval.Code != policycode.SubmitVerdictCitationUngrounded {
		t.Fatalf("code = %v want %v", eval.Code, policycode.SubmitVerdictCitationUngrounded)
	}
	if eval.Uncredited.Reason != "transformed" || eval.Uncredited.Query != directQuery {
		t.Fatalf("auth eval = %+v want an uncredited reason of transformed and the query %q", eval, directQuery)
	}

	narrowed, err := svc.EvaluateVerdictGrounding(narrowedCtx, sessID, badExcerpt, nil, nil)
	if err != nil {
		t.Fatalf("EvaluateVerdictGrounding(narrowed): %v", err)
	}
	if narrowed.Uncredited.Reason != "transformed" || narrowed.Uncredited.Query != "" {
		t.Fatalf("narrowed eval = %+v want transformed with empty query", narrowed)
	}
}
