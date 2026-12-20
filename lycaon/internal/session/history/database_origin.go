package history

import (
	"context"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/pkg/api"
)

// DatabaseCommandAnchors binds publication to the original live turn. Permanent
// ordinals survive a rewind, but their opening and command messages do not.
func (s *Service) DatabaseCommandAnchors(ctx context.Context, session, actor string, from relation.Origin) []string {
	if s == nil || s.transcriptStore == nil || session == "" || actor == "" || from.SessionID != session || from.Agent != actor ||
		from.Turn < 1 || from.MessageID == "" || from.ToolCallID == "" {
		return nil
	}
	transcript := s.transcriptStore
	current, err := transcript.ReadSourceTurn(ctx, session, 0)
	if err != nil || current.Number < from.Turn {
		return nil
	}
	anchor, err := transcript.ReadSourceTurn(ctx, session, from.Turn)
	if err != nil || anchor.Number != from.Turn || anchor.OpeningMessageID == "" {
		return nil
	}
	opening, err := transcript.GetMessage(ctx, session, anchor.OpeningMessageID)
	if err != nil || opening.ID != anchor.OpeningMessageID || opening.Ord < 1 {
		return nil
	}
	command, err := transcript.GetMessage(ctx, session, from.MessageID)
	if err != nil || command.ID != from.MessageID || command.Role != api.MessageRoleAssistant || command.Ord <= opening.Ord {
		return nil
	}
	if !hasCommandCall(&command, from.ToolCallID) {
		return nil
	}
	anchors := []string{anchor.OpeningMessageID}
	last := command.Ord
	for n := from.Turn; n < current.Number; {
		n++
		later, err := transcript.ReadSourceTurn(ctx, session, n)
		if err != nil || later.Number != n || later.OpeningMessageID == "" || later.OpeningMessageID == anchor.OpeningMessageID {
			return nil
		}
		end, err := transcript.GetMessage(ctx, session, later.OpeningMessageID)
		if err != nil || end.ID != later.OpeningMessageID || last >= end.Ord {
			return nil
		}
		last = end.Ord
		anchors = append(anchors, later.OpeningMessageID)
	}
	return anchors
}

func hasCommandCall(command *api.Message, id string) bool {
	matched := false
	for _, call := range command.ToolCalls {
		if call.ID == id {
			if matched || call.Name != "command" {
				return false
			}
			matched = true
		}
	}
	return matched
}
