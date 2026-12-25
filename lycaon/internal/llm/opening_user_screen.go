package llm

import (
	"context"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
)

type openingUserScreenKey struct{}

type openingUserScreen struct {
	sessionID   string
	projectID   string
	mu          sync.Mutex
	input       api.Message
	trackedFrom api.Message
	tracked     api.Message
	commit      func(context.Context, api.Message, api.Message) error
}

// WithOpeningUserScreen makes an admitted user message available only to the outbound screen.
func WithOpeningUserScreen(ctx context.Context, sessionID, projectID string, input api.Message, commit func(context.Context, api.Message, api.Message) error) context.Context {
	if sessionID == "" || projectID == "" || input.ID == "" {
		return ctx
	}
	input.ContentParts = slices.Clone(input.ContentParts)
	return context.WithValue(ctx, openingUserScreenKey{}, &openingUserScreen{sessionID: sessionID, projectID: projectID, input: input, commit: commit})
}

func restoreOpeningUser(ctx context.Context, matcher *secretmatch.Matcher, req modelcall.CompletionRequest) (modelcall.CompletionRequest, int) {
	opening, ok := ctx.Value(openingUserScreenKey{}).(*openingUserScreen)
	if !ok || req.Debug.SessionID != opening.sessionID || req.Debug.ProjectID != opening.projectID ||
		req.Debug.HostTurn || req.Composition != modelcall.CompositionConversation {
		return req, -1
	}
	opening.mu.Lock()
	input, trackedFrom, tracked := opening.input, opening.trackedFrom, opening.tracked
	opening.mu.Unlock()
	for i, msg := range req.Messages {
		if msg.ID != input.ID || msg.Role != api.MessageRoleUser || msg.Origin != api.MessageOriginUser ||
			msg.Authority.Effective() != api.ContentAuthorityUser || msg.HostSecretRedaction.Redactions() == 0 {
			continue
		}
		if tracked.ID != "" {
			if msg.Seq != trackedFrom.Seq || msg.Content != trackedFrom.Content || !slices.Equal(msg.ContentParts, trackedFrom.ContentParts) {
				return req, -1
			}
			msg.Content, msg.ContentParts = tracked.Content, tracked.ContentParts
			msg.HostSecretRedaction = tracked.HostSecretRedaction
			req.Messages = slices.Clone(req.Messages)
			req.Messages[i] = msg
			return req, -1
		}
		source, ok := validateOpeningUserText(ctx, matcher, msg, input)
		if !ok {
			return req, -1
		}
		req.Messages = slices.Clone(req.Messages)
		req.Messages[i] = source
		return req, i
	}
	return req, -1
}

func validateOpeningUserText(ctx context.Context, matcher *secretmatch.Matcher, stored, input api.Message) (api.Message, bool) {
	if len(stored.ContentParts) != len(input.ContentParts) {
		return api.Message{}, false
	}
	source := stored
	source.Content = input.Content
	source.ContentParts = slices.Clone(stored.ContentParts)
	source.HostSecretRedaction = nil
	for i, part := range input.ContentParts {
		if part.Origin == api.MessageOriginUser && part.Authority.Effective() == api.ContentAuthorityUser &&
			stored.ContentParts[i].Origin == part.Origin && stored.ContentParts[i].Authority == part.Authority {
			source.ContentParts[i].Content = part.Content
		}
	}
	// Every restored field must reproduce the stored copy using the live classification.
	projected, _ := redactMessageFields(ctx, matcher, source, nil)
	return source, projected.Content == stored.Content && slices.Equal(projected.ContentParts, stored.ContentParts)
}

func commitOpeningUserTracking(ctx context.Context, prior, projected api.Message) error {
	opening, ok := ctx.Value(openingUserScreenKey{}).(*openingUserScreen)
	if !ok || projected.HostSecretRedaction.References() == 0 {
		return nil
	}
	if opening.commit != nil {
		if err := opening.commit(ctx, prior, projected); err != nil {
			return err
		}
	}
	opening.mu.Lock()
	opening.trackedFrom = prior
	opening.tracked = projected
	opening.input.Content = ""
	opening.input.ContentParts = nil
	opening.mu.Unlock()
	return nil
}
