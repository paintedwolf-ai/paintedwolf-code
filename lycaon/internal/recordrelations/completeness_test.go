package recordrelations

import (
	"context"
	"testing"
)

func TestCompletenessRulesValidateClosedReasons(t *testing.T) {
	want := map[Completeness][]IncompleteReason{
		DeliveryOnly:      {ReasonWithheld, ReasonBudget},
		RetainedBody:      {ReasonSettling, ReasonUnrecordedHistory, ReasonWithheld, ReasonNotRetained, ReasonUnreadable, ReasonNotCompleted, ReasonNotStarted, ReasonBudget},
		LedgerWindow:      {ReasonFileUnreadable, ReasonSettling, ReasonUnrecordedHistory, ReasonLedgerUnavailable, ReasonWithheld, ReasonNotRetained, ReasonBudget},
		GitHistory:        {ReasonShallowHistory, ReasonLedgerUnavailable, ReasonWithheld, ReasonBudget},
		InventoryRevision: {ReasonInventoryRevisionMoved, ReasonSettling, ReasonWithheld, ReasonNotRetained, ReasonNotCompleted, ReasonNotStarted, ReasonBudget},
		HostSnapshot:      {ReasonUnobserved, ReasonBudget},
	}
	for _, rule := range completenessRules {
		allowed := map[IncompleteReason]bool{}
		for _, r := range want[rule] {
			allowed[r] = true
		}
		for _, r := range incompleteReasons {
			if got := rule.Allows(r); got != allowed[r] {
				t.Errorf("%s.Allows(%s) = %v, want %v", rule, r, got, allowed[r])
			}
		}
		if rule.Allows("invented_reason") {
			t.Errorf("control failed: %s allowed unknown reason", rule)
		}
	}

	// A mixed relation can report gaps by kind in addition to every gap its
	// underlying reader could report before filtering.
	for _, rel := range All() {
		for _, reason := range want[rel.Completeness] {
			gaps, err := validateIncomplete(rel, []Incomplete{{Reason: reason, Count: 1}})
			if err != nil || len(gaps) != 1 || gaps[0].Reason != reason {
				t.Errorf("%s lost its %s gap: %v, %v", rel.Name, reason, gaps, err)
			}
		}
		_, err := validateIncomplete(rel, []Incomplete{{Reason: ReasonWithheldKind, Count: 1}})
		if (err == nil) != (len(rel.Kinds()) > 1) {
			t.Errorf("%s kinds %v: withheld kind returned %v", rel.Name, rel.Kinds(), err)
		}
	}

	readers := &Readers{
		GitCommits: func(context.Context, Request) ([]GitCommitsRow, []Incomplete, error) {
			return nil, []Incomplete{{Reason: ReasonShallowHistory, Subject: "main", Count: 1}}, nil
		},
		SystemInfo: func(context.Context, Request) ([]SystemInfoRow, []Incomplete, error) {
			return nil, []Incomplete{{Reason: ReasonShallowHistory, Subject: "main", Count: 1}}, nil
		},
	}
	_, cov, err := readers.Read(t.Context(), GitCommits, Request{})
	if err != nil || len(cov) != 1 || cov[0].Relation != GitCommits || cov[0].Reason != ReasonShallowHistory || cov[0].Subject != "main" || cov[0].Count != 1 {
		t.Fatalf("allowed git_commits incomplete = (%v, %v), want 1 shallow_history entry", cov, err)
	}
	if _, _, err := readers.Read(t.Context(), SystemInfo, Request{}); err == nil {
		t.Fatal("control failed: delivery_only relation accepted shallow_history reason")
	}
	readers.GitCommits = func(context.Context, Request) ([]GitCommitsRow, []Incomplete, error) {
		return nil, []Incomplete{{Reason: ReasonShallowHistory, Subject: "main", Count: 0}}, nil
	}
	if _, _, err := readers.Read(t.Context(), GitCommits, Request{}); err == nil {
		t.Fatal("control failed: non-positive incomplete count accepted")
	}
}
