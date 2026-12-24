package promptsource

import (
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/session/persondecisions"
	"github.com/lycaon/lycaon/internal/session/submissions"
)

type Inbox struct {
	Decisions   *persondecisions.Service
	Guidance    *guidancedelivery.Service
	Submissions *submissions.Service
}

func (m *Inbox) Build() promptloop.InboxDeps {
	deps := promptloop.InboxDeps{
		TakeUserSend:       m.Submissions.TakeSend,
		TakeDecisions:      m.Decisions.Take,
		TakePolicyFeedback: m.Guidance.TakePolicy,
		TakePhaseGuidance:  m.Guidance.TakePhase,
	}

	return deps
}
