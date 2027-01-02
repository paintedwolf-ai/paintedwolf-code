package sessionview

import (
	"context"
	"net/http"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type Projector struct {
	Workflows *workflow.RunManager
	Sessions  *session.Host
	Watches   *watch.Store
}

// New validates the projector's dependencies.
func New(p Projector) Projector {
	httpio.RequireDependencies("sessionview",
		httpio.Required{Name: "Sessions", Present: p.Sessions != nil},
		httpio.Required{Name: "Workflows", Present: p.Workflows != nil},
	)
	return p
}

// EnrichSession adds the state a chat's own row does not hold. A part that
// cannot be read is an error, never a chat that seems to lack it.
func (s *Projector) EnrichSession(ctx context.Context, sess *wire.Session) error {
	if sess == nil {
		return nil
	}
	var err error
	if sess.PromptPending, err = s.Sessions.Runner.SubmissionState.PromptPending(ctx, sess.ID); err != nil {
		return err
	}
	if sess.UI, err = s.Workflows.Presentation.ComputeSessionUI(ctx, sess.ID); err != nil {
		return err
	}
	if protection := s.Sessions.Chats.Protection.ProtectionStateForSession(sess.ID); protection != nil {
		if sess.UI == nil {
			sess.UI = &wire.SessionUiState{}
		}
		sess.UI.Protection = protection
	}
	if s.Watches != nil && s.Watches.Standing() != nil {
		prov, found, exists, err := s.Watches.Standing().LookupChatProvenance(ctx, sess.ID)
		if err != nil {
			return err
		}
		if found {
			if sess.UI == nil {
				sess.UI = &wire.SessionUiState{}
			}
			sess.UI.StandingWatch = &wire.SessionStandingWatchOrigin{
				WatchID:   prov.WatchID,
				WatchName: prov.WatchName,
				RunID:     prov.RunID,
				Deleted:   !exists,
			}
		}
	}
	return nil
}

func (s *Projector) EnrichWorkflowRun(ctx context.Context, run *wire.WorkflowRun) {
	if run == nil {
		return
	}
	if err := s.Workflows.Presentation.AttachRunUI(ctx, run); err != nil && !runstate.RunCannotContinue(err) {
		// What a client shows of the run is then not known, not what it was.
		run.UI = &wire.WorkflowRunUi{WaitsForUnread: string(runstate.UnreadRun)}
	}
}

func (s *Projector) EnrichWorkflowRuns(ctx context.Context, runs []*wire.WorkflowRun) {
	for _, run := range runs {
		s.EnrichWorkflowRun(ctx, run)
	}
}

func (s *Projector) WriteWorkflowRun(w http.ResponseWriter, r *http.Request, status int, run *wire.WorkflowRun) {
	s.EnrichWorkflowRun(r.Context(), run)
	httpio.WriteJSON(w, status, run)
}
