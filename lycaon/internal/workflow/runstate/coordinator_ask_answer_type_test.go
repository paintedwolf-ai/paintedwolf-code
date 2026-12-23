package runstate

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestCoordinatorAskKeepsQuestionAndAnswerForms(t *testing.T) {
	states := []CoordinatorAskState{CoordinatorAskPending, CoordinatorAskAnswered}
	answers := append([]api.FeedbackResponseType{"", "unknown"}, api.AllFeedbackResponseTypeValues()...)
	for _, state := range states {
		for _, requested := range api.AllFeedbackResponseTypeValues() {
			for _, answered := range answers {
				ask := CoordinatorAsk{ID: "ask", RunID: "run", Prompt: "question", State: state,
					ResponseType: requested, AnswerType: answered, CreatedAt: time.Unix(0, 0)}
				got, ok := CoordinatorAskFromVars(SetCoordinatorAsk(nil, ask))
				if state == CoordinatorAskAnswered && (answered == "" || answered == "unknown") {
					if ok {
						t.Errorf("accepted answered %s question with form %q", requested, answered)
					}
					continue
				}
				if !ok {
					t.Fatalf("state %s requested %s answered %q: record did not read back", state, requested, answered)
				}
				if got.ResponseType != requested || got.AnswerType != answered {
					t.Errorf("state %s requested %s answered %q: read %s/%q, want %s/%q",
						state, requested, answered, got.ResponseType, got.AnswerType, requested, answered)
				}
			}
		}
	}
}
