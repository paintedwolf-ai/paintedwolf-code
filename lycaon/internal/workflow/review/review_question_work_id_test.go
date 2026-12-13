package review

import (
	"net/url"
	"testing"
)

// For every registered question: its own ID resolves to its investigation and
// its review work ID to its review, whatever the claim ID looks like; an
// unregistered ID resolves to nothing.
func TestQuestionWorkResolvesByRegisteredIdentity(t *testing.T) {
	var questions []reviewQuestionWork
	for _, claim := range []string{"a", "a/review", "b:review", "review"} {
		questions = append(questions, reviewQuestionWork{ID: "question/" + url.PathEscape(claim), ClaimID: claim})
	}
	for _, q := range questions {
		if id, review, ok := questionWorkFor(questions, q.ID); !ok || review || id != q.ID {
			t.Fatalf("%q resolved to (%q, review=%v, ok=%v)", q.ID, id, review, ok)
		}
		if id, review, ok := questionWorkFor(questions, questionReviewWorkID(q.ID)); !ok || !review || id != q.ID {
			t.Fatalf("review of %q resolved to (%q, review=%v, ok=%v)", q.ID, id, review, ok)
		}
		if _, _, ok := questionWorkFor(questions, q.ClaimID); ok {
			t.Fatalf("unregistered %q resolved", q.ClaimID)
		}
	}
}
