package persondecisions

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// waitingChat is a chat with decisions and answers that wait, and the rows it
// was given.
type waitingChat struct {
	decisions []store.WaitingDecision
	answers   []api.Message
	rows      []api.Message
}

func (c *waitingChat) UndeliveredDecisions(context.Context, string) ([]store.WaitingDecision, error) {
	return c.decisions, nil
}

func (c *waitingChat) UndeliveredAnswers(context.Context, string) ([]api.Message, error) {
	return c.answers, nil
}

func (c *waitingChat) GetMessage(_ context.Context, _, id string) (api.Message, error) {
	return c.rows[slices.IndexFunc(c.rows, func(row api.Message) bool { return row.ID == id })], nil
}

func (c *waitingChat) Append(_ context.Context, _ string, rows ...api.Message) error {
	c.rows = append(c.rows, rows...)
	return nil
}

// The model reads what a person decided and answered in the order it happened.
func TestTakeKeepsTheOrderInWhichAPersonActed(t *testing.T) {
	const acts = 4
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	for mask := range 1 << acts {
		t.Run(fmt.Sprintf("%0*b", acts, mask), func(t *testing.T) {
			chat := &waitingChat{}
			var want []string
			for i := range acts {
				at, id := start.Add(time.Duration(i)*time.Second), fmt.Sprintf("act-%d", i)
				if mask>>i&1 == 0 {
					chat.answers = append(chat.answers, api.Message{ID: id, CreatedAt: at})
				} else {
					chat.decisions = append(chat.decisions, store.WaitingDecision{
						Decision:  api.CheckpointDecisionMeta{CheckpointID: id, Status: api.CheckpointStatusRejected},
						DecidedAt: at,
					})
					id = store.DecisionMessageID(id)
				}
				want = append(want, id)
			}
			service := New(chat, chat)
			service.SetAnswers(chat)
			taken, err := service.Take(t.Context(), "chat")
			testutil.FailErr(t, "take", err)
			var got []string
			for _, row := range taken {
				got = append(got, row.ID)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("the model reads %v, the person acted %v", got, want)
			}
		})
	}
}
