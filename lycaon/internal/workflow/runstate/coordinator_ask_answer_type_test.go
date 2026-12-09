package runstate

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestCoordinatorAskKeepsQuestionAndAnswerForms(t *testing.T) {
	states := []CoordinatorAskState{CoordinatorAskPending, CoordinatorAskAnswered}
	answers := append([]api.FeedbackResponseType{""}, api.AllFeedbackResponseTypeValues()...)
	for _, state := range states {
		for _, requested := range api.AllFeedbackResponseTypeValues() {
			for _, answered := range answers {
				ask := CoordinatorAsk{ID: "ask", RunID: "run", Prompt: "question", State: state,
					ResponseType: requested, AnswerType: answered, CreatedAt: time.Unix(0, 0)}
				got, ok := CoordinatorAskFromVars(SetCoordinatorAsk(nil, ask))
				if !ok {
					t.Fatalf("state %s requested %s answered %q: record did not read back", state, requested, answered)
				}
				want := answered
				if want == "" && state == CoordinatorAskAnswered {
					want = requested
				}
				if got.ResponseType != requested || got.AnswerType != want {
					t.Errorf("state %s requested %s answered %q: read %s/%q, want %s/%q",
						state, requested, answered, got.ResponseType, got.AnswerType, requested, want)
				}
			}
		}
	}
}
