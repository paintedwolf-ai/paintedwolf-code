package history

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/pkg/api"
)

type proposalHistory struct {
	Transcript
	turns    map[int]string
	messages map[string]api.Message
}

func (h proposalHistory) ReadSourceTurn(_ context.Context, session string, n int) (messageview.SourceTurn, error) {
	if session != "session" {
		return messageview.SourceTurn{}, errors.New("wrong session")
	}
	if n == 0 {
		n = 2
	}
	return messageview.SourceTurn{Number: n, OpeningMessageID: h.turns[n]}, nil
}

func (h proposalHistory) GetMessage(_ context.Context, session, id string) (api.Message, error) {
	message, ok := h.messages[id]
	if session != "session" || !ok {
		return api.Message{}, store.ErrMessageNotFound
	}
	return message, nil
}

func TestDatabaseCommandSourceTurn(t *testing.T) {
	for _, test := range []struct {
		name  string
		alter func(proposalHistory, *relation.Origin)
		valid bool
	}{
		{"delayed", func(proposalHistory, *relation.Origin) {}, true},
		{"retired anchor", func(h proposalHistory, _ *relation.Origin) { delete(h.messages, "opening") }, false},
		{"retired command", func(h proposalHistory, _ *relation.Origin) { delete(h.messages, "reply") }, false},
		{"wrong turn", func(h proposalHistory, _ *relation.Origin) {
			h.messages["opening"] = api.Message{ID: "opening", Ord: 3}
		}, false},
		{"later turn", func(h proposalHistory, _ *relation.Origin) { h.messages["next"] = api.Message{ID: "next", Ord: 2} }, false},
		{"missing boundary", func(h proposalHistory, _ *relation.Origin) { delete(h.turns, 2) }, false},
		{"wrong command", func(h proposalHistory, _ *relation.Origin) { h.messages["reply"].ToolCalls[0].Name = "verify" }, false},
		{"ambiguous call", func(h proposalHistory, _ *relation.Origin) {
			m := h.messages["reply"]
			m.ToolCalls = append(m.ToolCalls, m.ToolCalls[0])
			h.messages["reply"] = m
		}, false},
		{"different call", func(_ proposalHistory, o *relation.Origin) { o.ToolCallID = "another" }, false},
		{"different actor", func(_ proposalHistory, o *relation.Origin) { o.Agent = "worker" }, false},
		{"different session", func(_ proposalHistory, o *relation.Origin) { o.SessionID = "shadow" }, false},
		{"future", func(_ proposalHistory, o *relation.Origin) { o.Turn = 3 }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			transcript := proposalHistory{turns: map[int]string{1: "opening", 2: "next"}, messages: map[string]api.Message{
				"opening": {ID: "opening", Ord: 1, Role: api.MessageRoleUser},
				"reply":   {ID: "reply", Ord: 2, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call", Name: "command"}}},
				"next":    {ID: "next", Ord: 4, Role: api.MessageRoleUser},
			}}
			from := relation.Origin{SessionID: "session", Agent: "coordinator", Turn: 1, MessageID: "reply", ToolCallID: "call"}
			test.alter(transcript, &from)
			if got, err := DatabaseCommandAnchors(t.Context(), transcript, "session", "coordinator", from); err != nil || (len(got) == 2 && got[0] == "opening" && got[1] == "next") != test.valid {
				t.Fatalf("review attribution %v", got)
			}
		})
	}
}

// unreadableHistory fails the reads after the first few.
type unreadableHistory struct {
	proposalHistory
	left *int
}

var errHistory = errors.New("transcript could not be read")

func (h unreadableHistory) ReadSourceTurn(ctx context.Context, session string, n int) (messageview.SourceTurn, error) {
	if *h.left--; *h.left < 0 {
		return messageview.SourceTurn{}, errHistory
	}
	return h.proposalHistory.ReadSourceTurn(ctx, session, n)
}

func (h unreadableHistory) GetMessage(ctx context.Context, session, id string) (api.Message, error) {
	if *h.left--; *h.left < 0 {
		return api.Message{}, errHistory
	}
	return h.proposalHistory.GetMessage(ctx, session, id)
}

// Whichever read fails, the caller learns that the turn was not read, never
// that it is gone.
func TestDatabaseCommandAnchorsKeepAFailedRead(t *testing.T) {
	transcript := proposalHistory{turns: map[int]string{1: "opening", 2: "next"}, messages: map[string]api.Message{
		"opening": {ID: "opening", Ord: 1, Role: api.MessageRoleUser},
		"reply":   {ID: "reply", Ord: 2, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call", Name: "command"}}},
		"next":    {ID: "next", Ord: 4, Role: api.MessageRoleUser},
	}}
	from := relation.Origin{SessionID: "session", Agent: "coordinator", Turn: 1, MessageID: "reply", ToolCallID: "call"}
	for reads := 0; ; reads++ {
		left := reads
		got, err := DatabaseCommandAnchors(t.Context(), unreadableHistory{transcript, &left}, "session", "coordinator", from)
		if left >= 0 {
			if err != nil || len(got) != 2 || reads == 0 {
				t.Fatalf("complete read = %v, %v", got, err)
			}
			return
		}
		if !errors.Is(err, errHistory) || got != nil {
			t.Fatalf("after %d reads: %v, %v", reads, got, err)
		}
	}
}
