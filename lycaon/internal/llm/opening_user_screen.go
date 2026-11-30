package llm

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/pkg/api"
)

type openingUserScreenKey struct{}

type openingUserScreen struct {
	sessionID string
	projectID string
	input     api.Message
	commit    func(context.Context, api.Message, api.Message) error
}

// WithOpeningUserScreen makes an admitted user message available only to the outbound screen.
func WithOpeningUserScreen(ctx context.Context, sessionID, projectID string, input api.Message, commit func(context.Context, api.Message, api.Message) error) context.Context {
	if sessionID == "" || projectID == "" || input.ID == "" {
		return ctx
	}
	input.ContentParts = slices.Clone(input.ContentParts)
	return context.WithValue(ctx, openingUserScreenKey{}, openingUserScreen{sessionID: sessionID, projectID: projectID, input: input, commit: commit})
}

func restoreOpeningUser(ctx context.Context, req modelcall.CompletionRequest) (modelcall.CompletionRequest, int) {
	opening, ok := ctx.Value(openingUserScreenKey{}).(openingUserScreen)
	if !ok || req.Debug.SessionID != opening.sessionID || req.Debug.ProjectID != opening.projectID ||
		req.Debug.HostTurn || req.Composition != modelcall.CompositionConversation {
		return req, -1
	}
	for i, msg := range req.Messages {
		if msg.ID != opening.input.ID || msg.Role != api.MessageRoleUser || msg.Origin != api.MessageOriginUser ||
			msg.Authority != api.ContentAuthorityUser || msg.HostSecretRedaction.Redactions() == 0 {
			continue
		}
		if len(msg.ContentParts) != len(opening.input.ContentParts) {
			return req, -1
		}
		msg.ContentParts = slices.Clone(msg.ContentParts)
		for j, part := range opening.input.ContentParts {
			if part.Origin == api.MessageOriginUser && part.Authority == api.ContentAuthorityUser &&
				msg.ContentParts[j].Origin == part.Origin && msg.ContentParts[j].Authority == part.Authority {
				msg.ContentParts[j].Content = part.Content
			}
		}
		msg.Content = opening.input.Content
		msg.HostSecretRedaction = nil
		req.Messages = slices.Clone(req.Messages)
		req.Messages[i] = msg
		return req, i
	}
	return req, -1
}

func commitOpeningUserTracking(ctx context.Context, prior, projected api.Message) error {
	opening, ok := ctx.Value(openingUserScreenKey{}).(openingUserScreen)
	if !ok || opening.commit == nil || opening.input.ID != projected.ID || projected.HostSecretRedaction.References() == 0 {
		return nil
	}
	return opening.commit(ctx, prior, projected)
}
