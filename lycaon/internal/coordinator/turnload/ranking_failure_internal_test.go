package turnload

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/decide"
)

// Turn loading reports engine errors through decide's one classification:
// the receipt reason names it, each classification gets its own model-facing
// failure, and only cancellation leaves the full catalog unforced.
func TestEngineErrorsProjectDecideClassification(t *testing.T) {
	engineErrors := []error{
		decide.ErrUnavailable, decide.ErrDisabled, decide.ErrDeadline, decide.ErrEngine,
		context.DeadlineExceeded, context.Canceled, errors.New("unclassified"),
	}
	failures := map[decide.AbstainReason]RankingFailure{}
	for _, base := range engineErrors {
		err := fmt.Errorf("rank: %w", base)
		reason := decide.AbstainReasonFor(err)
		if got := abstainReason(err); !strings.HasPrefix(got, string(reason)) {
			t.Fatalf("%v: reason %q does not name %q", err, got, reason)
		}
		failure := rankingFailure(err)
		if prior, seen := failures[reason]; seen && prior != failure {
			t.Fatalf("%v: %q maps to %q and %q", err, reason, prior, failure)
		}
		failures[reason] = failure
		if failure.RequiresFullCatalog() == (reason == decide.AbstainCanceled) {
			t.Fatalf("%v: %q requires full catalog = %v", err, reason, failure.RequiresFullCatalog())
		}
	}
	projected := map[RankingFailure]bool{}
	for _, failure := range failures {
		projected[failure] = true
	}
	if len(projected) != len(failures) {
		t.Fatalf("classifications %v share a ranking failure", failures)
	}
}
