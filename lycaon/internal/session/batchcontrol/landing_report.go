package batchcontrol

import (
	"context"
	"log/slog"
)

// noGeneration stands for a worker generation that could not be read. No
// landing counts as reported by an answer that holds it.
const noGeneration = int64(-1)

// RequestStarts notes what worker changes the chat's next model request can
// know of. It is read before the request is assembled, so a change that comes
// in while the answer is written is not among them.
func (m *Service) RequestStarts(ctx context.Context, sessionID string) {
	if m == nil || m.workerQueue == nil || sessionID == "" {
		return
	}
	generation, err := m.workerQueue.ParentGeneration(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "read worker generation for a request", "session_id", sessionID, "error", err)
		generation = noGeneration
	}
	m.requested.Store(sessionID, generation)
}

// AnswerCommitted notes that the last request's answer ended its turn.
func (m *Service) AnswerCommitted(sessionID string) {
	if m == nil || sessionID == "" {
		return
	}
	if generation, ok := m.requested.Load(sessionID); ok {
		m.answered.Store(sessionID, generation)
	}
}

// landingReport is whether an answer has been given that knew of a landing.
// The reminder to try and report the landed work then has nothing left to say.
type landingReport struct {
	batch      *Service
	sessionID  string
	generation int64
}

func (landingReport) Observe() {}

func (r landingReport) Observed() bool {
	answered, ok := r.batch.answered.Load(r.sessionID)
	return ok && answered >= r.generation
}
