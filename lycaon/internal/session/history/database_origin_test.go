package history

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/messageview"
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
		return api.Message{}, errors.New("missing")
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
			service := Service{transcriptStore: transcript}
			if got := service.DatabaseCommandAnchors(t.Context(), "session", "coordinator", from); (len(got) == 2 && got[0] == "opening" && got[1] == "next") != test.valid {
				t.Fatalf("review attribution %v", got)
			}
		})
	}
}
