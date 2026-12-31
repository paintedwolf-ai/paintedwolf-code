package projectcontrol

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
	List(ctx context.Context) ([]*api.Session, error)
	ReassignSessionsWorkspaceRoot(ctx context.Context, projectID, fromRootID, toRootID string) error
	UpdateSession(ctx context.Context, id string, fn func(*api.Session)) error
}

type TranscriptStore interface {
	ReadSourceTurn(ctx context.Context, id string, number int) (messageview.SourceTurn, error)
}
type Projects interface {
	Get(context.Context, string) (*project.Project, error)
}
type Workers interface {
	List(context.Context, string, ...api.WorkerStatus) ([]api.WorkerTask, error)
}
type WorkerAbort interface {
	AbortWorkerJobs(ctx context.Context, projectID string, jobIDs []string, reason string) error
}
type Stops interface {
	Abort(context.Context, string, string) error
}
type Status interface {
	PublishIdle(context.Context, string, api.SessionIdleDisposition)
}
type Admission interface {
	RoundComplete(context.Context, string) bool
	MaybePromote(context.Context, string)
}

// Prompts tells whether a chat has a person's message that the host will still
// run or has not closed.
type Prompts interface {
	PromptOpen(context.Context, string) (bool, error)
}
type Batch interface{ Reconcile(context.Context, string) }
type Instructions interface {
	ActiveWorkflowRunID(context.Context, string) string
}
type Transcript interface {
	AppendPlain(context.Context, string, ...api.Message) error
}
type Anchors interface {
	Emit(context.Context, string, anchor.ID, anchor.Envelope)
}
type OverlayPromoter interface {
	PromoteOverlay(context.Context, string, string, api.PromoteOverlayInput) (api.WorkerMergeResult, error)
	RejectOverlay(context.Context, string, string, string) (api.OverlayRejectOutcome, error)
	// DiscardUnreadable gives up the changes of an ended job that cannot be read.
	DiscardUnreadable(ctx context.Context, sessionID, jobID string) error
}
type Service struct {
	sessionStore              Sessions
	transcriptStore           TranscriptStore
	projects                  Projects
	workers                   Workers
	workerAbort               WorkerAbort
	stops                     Stops
	status                    Status
	admission                 Admission
	prompts                   Prompts
	batch                     Batch
	instructions              Instructions
	transcript                Transcript
	anchors                   Anchors
	overlayPromoter           OverlayPromoter
	rootHistory               *projectroot.History
	pendingRootBaselines      sync.Map
	reassignedFromRoot        sync.Map
	lastSessionPosture        sync.Map
	pendingPostureBaselines   sync.Map
	lastSessionExternalHidden sync.Map
	pendingExternalBaselines  sync.Map
	processes                 *bgprocess.Registry
	names                     workercompletion.WorkerNames
}

func New(sessionStore Sessions, transcriptStore TranscriptStore, stops Stops, status Status, admission Admission, batch Batch, instructions Instructions, transcript Transcript) *Service {
	return &Service{sessionStore: sessionStore, transcriptStore: transcriptStore, stops: stops, status: status, admission: admission, batch: batch, instructions: instructions, transcript: transcript}
}
func (s *Service) SetProjects(projects Projects) {
	s.projects = projects
	// Registries that expose the promotion-commit observer get roots-changed
	// kicks wired for draft promotion relabeling; the interface is optional
	// so test fakes need not implement it.
	if observer, ok := projects.(interface {
		SetRootsChangedObserver(project.RootsChangedObserver)
	}); ok {
		observer.SetRootsChangedObserver(s.EnqueueRootsChangedKick)
	}
	if s.rootHistory != nil {
		if holder, ok := projects.(interface{ SetRootHistory(*projectroot.History) }); ok {
			holder.SetRootHistory(s.rootHistory)
		}
	}
}
func (s *Service) SetPrompts(prompts Prompts)         { s.prompts = prompts }
func (s *Service) SetWorkers(workers Workers)         { s.workers = workers }
func (s *Service) SetWorkerAbort(workers WorkerAbort) { s.workerAbort = workers }
func (s *Service) SetAnchors(anchors Anchors)         { s.anchors = anchors }

// SetWorkerNames names the workers that notices about bound work report.
func (s *Service) SetWorkerNames(names workercompletion.WorkerNames) { s.names = names }

// SetRootHistory selects the attachment change record root changes advance.
func (s *Service) SetRootHistory(history *projectroot.History) {
	s.rootHistory = history
	if s.projects != nil {
		if holder, ok := s.projects.(interface{ SetRootHistory(*projectroot.History) }); ok {
			holder.SetRootHistory(history)
		}
	}
}

func (s *Service) SetProcesses(processes *bgprocess.Registry) { s.processes = processes }
