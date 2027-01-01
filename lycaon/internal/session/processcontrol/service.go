package processcontrol

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(context.Context, string) (*api.Session, error)
}
type Verification interface {
	RecordSourceRunTerminal(context.Context, *api.Session, string, string, tools.SourceRunCapture, time.Time)
}
type ToolPolicy interface {
	AfterToolMessage(context.Context, *api.Session, string, map[string]any, string, int, guidance.ToolResultFacts) string
}
type Guidance interface {
	Emit(context.Context, string, anchor.ID, anchor.Envelope)
}
type Waits interface {
	WaitReportPending(ctx context.Context, sessionID, handle string)
}
type Nudges interface {
	// NudgeProcessRefused returns nil when no wait of the session is for the handle.
	NudgeProcessRefused(context.Context, string, string, anchor.Envelope) *actionoutcome.Ticket
	// EndProcessWait reports whether the session's wait took the handle's end.
	EndProcessWait(ctx context.Context, sessionID, handle string, env anchor.Envelope) (taken bool, err error)
}
type Service struct {
	Background   *bgprocess.Registry
	Held         *heldcall.Registry
	Verification Verification
	ToolPolicy   ToolPolicy
	Guidance     Guidance
	store        Sessions
	waits        Waits
	nudges       Nudges
	watches      *watch.Store
	database     db.Handle
	commandEnded func(ctx context.Context, projectID string)
	Runs         *processruns.Store
}

func New(database db.Handle, sessions Sessions, verification Verification, policy ToolPolicy, guidance Guidance) *Service {
	s := &Service{database: database, store: sessions, Verification: verification, ToolPolicy: policy, Guidance: guidance}
	s.Runs = processruns.New(database, actionoutcome.BootID(), s.screenRunCommand)
	return s
}

func (s *Service) screenRunCommand(ctx context.Context, start processruns.Start) string {
	var output *bgprocess.Output
	if s.Background != nil {
		output = s.Background.Output
	}
	return output.ScreenCommand(ctx, captureprojection.ScopeFor(start.ProjectID, start.RootSessionID, start.SessionID), start.Command)
}

// SetCommandEnded sets what hears the project of every visible command that ended.
func (s *Service) SetCommandEnded(fn func(ctx context.Context, projectID string)) {
	s.commandEnded = fn
}

func (s *Service) SetLoop(waits Waits, nudges Nudges) { s.waits, s.nudges = waits, nudges }
func (s *Service) SetWatches(watches *watch.Store)    { s.watches = watches }

// LedgerJobs returns the session's running commands, those whose exit it has
// not been shown, and any watch on them.
func (s *Service) LedgerJobs(sessionID string) []bgprocess.JobSnapshot {
	if s == nil || s.Background == nil {
		return nil
	}
	jobs := s.unshownJobs(sessionID, s.Background.LedgerJobs(sessionID))
	if len(jobs) == 0 || !s.watches.Configured() {
		return jobs
	}
	watched := s.watches.WatchedCommandHandles(context.Background(), sessionID)
	if len(watched) == 0 {
		return jobs
	}
	for i := range jobs {
		jobs[i].WatchHandle = watched[jobs[i].Handle]
	}
	return jobs
}

func (s *Service) unshownJobs(sessionID string, jobs []bgprocess.JobSnapshot) []bgprocess.JobSnapshot {
	if !slices.ContainsFunc(jobs, func(job bgprocess.JobSnapshot) bool { return job.Exited }) {
		return jobs
	}
	ctx := context.Background()
	rows, err := owedresults.Open(ctx, s.database, sessionID)
	if err != nil {
		// Nothing says these ends were shown.
		slog.ErrorContext(ctx, "read commands the session is owed", "session_id", sessionID, "err", err)
		return jobs
	}
	return slices.DeleteFunc(jobs, func(job bgprocess.JobSnapshot) bool {
		return job.Exited && !slices.ContainsFunc(rows, func(row owedresults.Row) bool {
			return row.Occurrence == owedresults.Occurrence{Kind: owedresults.KindProcess, SourceID: job.Handle, Attempt: int64(job.Attempt)}
		})
	})
}

func (s *Service) HasActionableWatches(ctx context.Context, sessionID string) bool {
	if s == nil || !s.watches.Configured() {
		return false
	}
	sess, err := s.store.Get(ctx, sessionID)
	if err != nil || sess == nil {
		ok, _ := watch.HasActionableWatches(ctx, s.watches, watch.SessionOwner(sessionID))
		return ok
	}
	if sess.IsWorkerChild() {
		var count int
		_ = s.watches.Database().QueryRowContext(ctx, `SELECT COUNT(*) FROM watch_registrations wr
			WHERE wr.session_id = ? AND wr.owner_kind = 'job'
			  AND (wr.state = 'live' OR EXISTS (
			      SELECT 1 FROM watch_matches wm WHERE wm.watch_id = wr.watch_id AND wm.reservation_state = 'pending'
			  ))`, sessionID).Scan(&count)
		return count > 0
	}
	ok, _ := watch.HasActionableWatches(ctx, s.watches, watch.SessionOwner(sessionID))
	return ok
}
func (s *Service) Run(ctx context.Context, spec heldcall.Spec, fn heldcall.Func) (heldcall.Outcome, error) {
	if s.Held == nil {
		settled := fn(ctx)
		return heldcall.Outcome{Settled: &settled}, nil
	}
	return s.Held.Run(ctx, spec, fn)
}
