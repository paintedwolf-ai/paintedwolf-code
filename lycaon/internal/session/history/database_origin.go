package history

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/pkg/api"
)

// DatabaseCommandAnchors binds publication to the original live turn. Permanent
// ordinals survive a rewind, but their opening and command messages do not. No
// anchors means that turn is gone; an error means that it could not be read.
func DatabaseCommandAnchors(ctx context.Context, transcript Transcript, session, actor string, from relation.Origin) ([]string, error) {
	if transcript == nil || session == "" || actor == "" || from.SessionID != session || from.Agent != actor ||
		from.Turn < 1 || from.MessageID == "" || from.ToolCallID == "" {
		return nil, nil
	}
	current, err := transcript.ReadSourceTurn(ctx, session, 0)
	if err != nil {
		return nil, absent(err)
	}
	if current.Number < from.Turn {
		return nil, nil
	}
	anchor, err := transcript.ReadSourceTurn(ctx, session, from.Turn)
	if err != nil {
		return nil, absent(err)
	}
	if anchor.Number != from.Turn || anchor.OpeningMessageID == "" {
		return nil, nil
	}
	opening, err := transcript.GetMessage(ctx, session, anchor.OpeningMessageID)
	if err != nil {
		return nil, absent(err)
	}
	if opening.ID != anchor.OpeningMessageID || opening.Ord < 1 {
		return nil, nil
	}
	command, err := transcript.GetMessage(ctx, session, from.MessageID)
	if err != nil {
		return nil, absent(err)
	}
	if command.ID != from.MessageID || command.Role != api.MessageRoleAssistant || command.Ord <= opening.Ord {
		return nil, nil
	}
	if !hasCommandCall(&command, from.ToolCallID) {
		return nil, nil
	}
	anchors := []string{anchor.OpeningMessageID}
	last := command.Ord
	for n := from.Turn; n < current.Number; {
		n++
		later, err := transcript.ReadSourceTurn(ctx, session, n)
		if err != nil {
			return nil, absent(err)
		}
		if later.Number != n || later.OpeningMessageID == "" || later.OpeningMessageID == anchor.OpeningMessageID {
			return nil, nil
		}
		end, err := transcript.GetMessage(ctx, session, later.OpeningMessageID)
		if err != nil {
			return nil, absent(err)
		}
		if end.ID != later.OpeningMessageID || last >= end.Ord {
			return nil, nil
		}
		last = end.Ord
		anchors = append(anchors, later.OpeningMessageID)
	}
	return anchors, nil
}

// absent keeps every failure except a message that no longer exists.
func absent(err error) error {
	if errors.Is(err, store.ErrMessageNotFound) {
		return nil
	}
	return err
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
