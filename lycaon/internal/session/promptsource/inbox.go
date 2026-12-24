package promptsource

import (
	"context"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/session/submissions"
	"github.com/lycaon/lycaon/pkg/api"
)

type Inbox struct {
	Guidance    *guidancedelivery.Service
	Submissions *submissions.Service
	// Instructions stores a worker's new instructions before a model call.
	Instructions func(ctx context.Context, sessionID string) ([]api.Message, error)
}

func (m *Inbox) Build() promptloop.InboxDeps {
	deps := promptloop.InboxDeps{
		TakeUserSend:       m.Submissions.TakeSend,
		TakePolicyFeedback: m.Guidance.TakePolicy,
		TakePhaseGuidance:  m.Guidance.TakePhase,
		TakeInstructions:   m.Instructions,
	}

	return deps
}
