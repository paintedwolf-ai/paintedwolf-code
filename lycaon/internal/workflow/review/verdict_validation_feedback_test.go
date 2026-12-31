package review

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

func TestVerdictInvalidDetailsPreservesClaimRepairFacts(t *testing.T) {
	missing := []string{"secret-gates-hold"}
	err := errors.Join(&toolrejection.ToolReject{Code: policycode.SubmitVerdictInvalid, Data: map[string]any{
		"reason": "claim_outcome_required", "missing_claim_ids": missing, "expected_claim_ids": missing,
	}}, errors.New("another invalid field"))
	data := verdictInvalidDetails("{verdict: CHALLENGED}", err)
	if data["reason"] != "claim_outcome_required" || !slices.Equal(data["missing_claim_ids"].([]string), missing) || !slices.Equal(data["expected_claim_ids"].([]string), missing) {
		t.Fatalf("lost structured repair: %+v", data)
	}
	if data["expected_call"] != describeVerdictCall("{verdict: CHALLENGED}") || data["issues"] != err.Error() {
		t.Fatalf("lost schema or independent issues: %+v", data)
	}
	ordinary := verdictInvalidDetails("{}", errors.New("wrong field"))
	if ordinary["reason"] != "wrong field" {
		t.Fatalf("lost ordinary error: %+v", ordinary)
	}
}

func TestVerdictGroundingRejectDetailsPreservesUncreditedReasonAndQuery(t *testing.T) {
	out := runstate.ReviewOutcome{
		UngroundedCount: 1,
		Uncredited:      evidence.ResolvedUncreditedCitation{Reason: "stale_snapshot", Database: "records.db", Query: "SELECT 1"},
	}
	details := verdictGroundingRejectDetails("{}", out)
	if details["citation_uncredited_reason"] != "stale_snapshot" || details["citation_uncredited_query"] != "SELECT 1" {
		t.Fatalf("verdictGroundingRejectDetails lost uncredited reason/query: %+v", details)
	}
	withoutQuery := verdictGroundingRejectDetails("{}", runstate.ReviewOutcome{
		UngroundedCount: 1,
		Uncredited:      evidence.ResolvedUncreditedCitation{Reason: "not_in_ledger"},
	})
	if withoutQuery["citation_uncredited_reason"] != "not_in_ledger" {
		t.Fatalf("missing citation_uncredited_reason: %+v", withoutQuery)
	}
	if _, hasQuery := withoutQuery["citation_uncredited_query"]; hasQuery {
		t.Fatalf("empty uncredited query should be omitted: %+v", withoutQuery)
	}
}
