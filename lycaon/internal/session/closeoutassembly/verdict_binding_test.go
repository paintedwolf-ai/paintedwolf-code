package closeoutassembly

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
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
	const directQuery = `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages"`
	evidence.ClearUncreditedRecords(sessID)
	t.Cleanup(func() { evidence.ClearUncreditedRecords(sessID) })
	evidence.RecordUncreditedRecord(sessID, evidence.UncreditedRecordEntry{
		Relation:     "messages",
		EvidenceKind: "recall",
		Reason:       "transformed",
		DirectQuery:  directQuery,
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
		Code:             guidance.VerdictCitationUngroundedCode,
		UngroundedSample: []string{"command#1"},
	}
	attachVerdictUncredited(authCtx, sessID, 1, visibleRoots, &eval)
	if eval.UncreditedReason != "transformed" || eval.UncreditedQuery != directQuery {
		t.Fatalf("authorized verdict eval = %+v want transformed + directQuery", eval)
	}

	narrowed := guidance.VerdictGroundingEval{
		Code:             guidance.VerdictCitationUngroundedCode,
		UngroundedSample: []string{"command#1"},
	}
	attachVerdictUncredited(narrowedCtx, sessID, 1, visibleRoots, &narrowed)
	if narrowed.UncreditedReason != "transformed" || narrowed.UncreditedQuery != "" {
		t.Fatalf("narrowed verdict eval = %+v want empty query", narrowed)
	}

	for _, h := range []string{"command#999999", "recall#99", "read#9"} {
		unrelated := guidance.VerdictGroundingEval{
			Code:             guidance.VerdictCitationUngroundedCode,
			UngroundedSample: []string{h},
		}
		attachVerdictUncredited(authCtx, sessID, 1, visibleRoots, &unrelated)
		if unrelated.UncreditedReason != "" || unrelated.UncreditedQuery != "" {
			t.Fatalf("unrelated %s verdict eval = %+v want omitted", h, unrelated)
		}
	}

	laterTurn := guidance.VerdictGroundingEval{
		Code:             guidance.VerdictCitationUngroundedCode,
		UngroundedSample: []string{"command#1"},
	}
	attachVerdictUncredited(authCtx, sessID, 2, visibleRoots, &laterTurn)
	if laterTurn.UncreditedReason != "" || laterTurn.UncreditedQuery != "" {
		t.Fatalf("later turn verdict eval = %+v want omitted", laterTurn)
	}
}
