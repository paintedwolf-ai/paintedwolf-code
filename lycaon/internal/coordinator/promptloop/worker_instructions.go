package promptloop

import "context"

// takeInstructions puts the instructions sent since the last model call into
// the worker's conversation, where every later request finds them.
func (l *turnInbox) takeInstructions(ctx context.Context, sessionID string, state *promptLoopTurnState) error {
	if l.Deps.TakeInstructions == nil {
		return nil
	}
	messages, err := l.Deps.TakeInstructions(ctx, sessionID)
	if err != nil {
		return err
	}
	state.history = append(state.history, messages...)
	return nil
}
