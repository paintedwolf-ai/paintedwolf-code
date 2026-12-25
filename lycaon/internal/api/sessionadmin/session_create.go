package sessionadmin

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/projectview"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	sessionposture "github.com/lycaon/lycaon/internal/session/posture"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Lifecycle) HandleCreateSession(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	perf := observability.StartPerformanceOperation("session.create.accept", nil)
	outcome := "error"
	projectID := ""
	var sessionID string
	defer func() {
		attrs := []any{"outcome", outcome, "http_path", r.URL.Path}
		if projectID != "" {
			attrs = append(attrs, "project_id", projectID)
		}
		if sessionID != "" {
			attrs = append(attrs, "session_id", sessionID)
		}
		perf.End(outcome)
		observability.LogLatency("session_bind", "create session", started, attrs...)
	}()

	var req wire.CreateSessionRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}

	projectID = strings.TrimSpace(req.ProjectID)
	req.ProviderID = strings.TrimSpace(req.ProviderID)
	req.Model = strings.TrimSpace(req.Model)
	switch {
	case projectID == "":
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "project_id is required")
		return
	case req.Posture == "":
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "posture is required")
		return
	case !sessionposture.Valid(req.Posture):
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "invalid session posture")
		return
	case (req.ProviderID == "") != (req.Model == ""):
		s.responses.FailReason(w, wire.ApiErrorCodeInvalidRequest, "provider_id and model must be set together")
		return
	}
	if req.ProviderID != "" {
		if err := s.LLMService.ValidateModelRef(r.Context(), llm.ModelRef{
			ProviderID: req.ProviderID,
			Model:      req.Model,
		}, llm.PolicySlotCoordinator); err != nil {
			s.responses.ModelAssignmentError(w, r, err)
			return
		}
	}
	perf.Mark("validate")

	sess, err := s.createPreparingSession(r.Context(), req, nil)
	if err != nil {
		s.WriteSessionCreationError(w, r, err)
		return
	}
	perf.Mark("persist")
	sessionID = sess.ID
	perf.SetDimension("session_id", sessionID)
	perf.SetDimension("project_id", projectID)
	outcome = "accepted"
	httpio.WriteJSON(w, http.StatusAccepted, sess)
	s.scheduleCreatedSession(r.Context(), req, sess)
	perf.Mark("publish")
}

// SessionReservation names an ID reserved before creation and the write that
// commits with the chat.
type SessionReservation struct {
	ID     string
	Commit func(context.Context, *sql.Tx) error
}

// CreateReservedSession commits a preparing chat under a reserved ID and then
// prepares it in the background as an ordinary create does.
func (s *Lifecycle) CreateReservedSession(ctx context.Context, req wire.CreateSessionRequest, reservation SessionReservation) (*wire.Session, error) {
	sess, err := s.createPreparingSession(ctx, req, &reservation)
	if err != nil {
		return nil, err
	}
	s.scheduleCreatedSession(ctx, req, sess)
	return sess, nil
}

// RemoveUnfinishedLaunches deletes the empty chats of blueprint launches that an
// engine stop kept from answering. The person launches again and gets the only
// chat. It runs before the engine takes requests: a live launch looks the same.
func (s *Lifecycle) RemoveUnfinishedLaunches(ctx context.Context) error {
	ids, err := s.Workflows.Blueprints.Scaffold.UnfinishedBlueprintLaunches(ctx)
	if err != nil {
		return err
	}
	var left bootrecovery.Items
	for _, id := range ids {
		deleteErr := s.SessionStore.Delete(ctx, id)
		if errors.Is(deleteErr, sessionstore.ErrSessionNotFound) {
			deleteErr = nil
		}
		if err := left.Settled(ctx, bootrecovery.ItemChat, id, deleteErr); err != nil {
			return err
		}
	}
	return left.Err()
}

// ResumePreparingSessions restarts preparation that an engine stop interrupted.
// Each chat settles on its own: one that cannot resume records its failure and
// leaves the others to theirs.
func (s *Lifecycle) ResumePreparingSessions(ctx context.Context) error {
	ids, err := s.SessionStore.ListPreparingSessionIDs(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.resumePreparingSession(ctx, id); err != nil && !errors.Is(err, sessionstore.ErrSessionNotFound) {
			s.settlePreparation(ctx, id, err)
		}
	}
	return nil
}

func (s *Lifecycle) resumePreparingSession(ctx context.Context, id string) error {
	sess, err := s.SessionStore.Get(ctx, id)
	if err != nil {
		return err
	}
	if starts := s.taskStarts(); starts != nil {
		if err := starts.EnsureSessionStart(ctx, sess.ProjectID, sess.ID); err != nil {
			return err
		}
	}
	s.scheduleCreatedSession(ctx, wire.CreateSessionRequest{
		ProjectID: sess.ProjectID, WorkspaceRootID: sess.WorkspaceRootID, Posture: sess.Posture,
		ProviderID: sess.ProviderID, Model: sess.Model,
	}, sess)
	return nil
}

func (s *Lifecycle) scheduleCreatedSession(ctx context.Context, req wire.CreateSessionRequest, sess *wire.Session) {
	s.sourceWatch.ScheduleSourceInventory(ctx, sess.ProjectID)
	s.prepareCreatedSession(ctx, req, sess)
}

func (s *Lifecycle) createPreparingSession(ctx context.Context, req wire.CreateSessionRequest, reservation *SessionReservation) (*wire.Session, error) {
	projectID := strings.TrimSpace(req.ProjectID)
	p, err := s.Projects.Get(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if len(p.Roots) > 0 {
		rootID, _, resolveErr := project.ResolveWorkspaceRoot(p, req.WorkspaceRootID)
		if resolveErr != nil {
			if errors.Is(resolveErr, project.ErrNotFound) {
				return nil, sessionstore.ErrWorkspaceRootNotFound
			}
			return nil, resolveErr
		}
		req.WorkspaceRootID = rootID
	}
	if reservation == nil {
		reservation = &SessionReservation{ID: uuid.NewString()}
	}
	return s.createSession(ctx, req, projectID, wire.SessionStatusPreparing, *reservation)
}

// createSession stores a chat together with the boundary task review compares
// against, so neither exists without the other.
func (s *Lifecycle) createSession(ctx context.Context, req wire.CreateSessionRequest, projectID string, status wire.SessionStatus, reservation SessionReservation) (*wire.Session, error) {
	return s.SessionStore.CreateReserved(ctx, reservation.ID, req, projectID, status, func(ctx context.Context, tx *sql.Tx) error {
		if reservation.Commit != nil {
			if err := reservation.Commit(ctx, tx); err != nil {
				return err
			}
		}
		if starts := s.taskStarts(); starts != nil {
			return starts.RecordSessionStart(ctx, tx, projectID, reservation.ID)
		}
		return nil
	})
}

// taskStarts is nil on a host without source history.
func (s *Lifecycle) taskStarts() *sourceledger.Checkpoints {
	if s.sourceWorkspace == nil || s.sourceWorkspace.SourceLedger == nil {
		return nil
	}
	return s.sourceWorkspace.SourceLedger.Checkpoints
}

func (s *Lifecycle) prepareCreatedSession(parent context.Context, req wire.CreateSessionRequest, sess *wire.Session) {
	s.background.Go(parent, func(ctx context.Context) {
		perf := observability.StartPerformanceOperation("session.create.prepare", map[string]string{
			"project_id": sess.ProjectID, "session_id": sess.ID,
		})
		outcome := "error"
		defer func() { perf.End(outcome) }()
		p, err := s.Projects.Get(ctx, sess.ProjectID)
		if err == nil && len(p.Roots) > 0 {
			rootID, workspacePath, resolveErr := project.ResolveWorkspaceRoot(p, req.WorkspaceRootID)
			if resolveErr != nil {
				err = resolveErr
			} else {
				req.WorkspaceRootID = rootID
				err = s.prepareSessionWorkspace(ctx, p, rootID, workspacePath)
			}
		}
		perf.Mark("workspace")
		if err == nil {
			var moved bool
			moved, err = s.Projects.TouchLastOpened(ctx, sess.ProjectID)
			if err == nil && moved {
				projectview.PublishTouch(s.Projects, s.Events, ctx, sess.ProjectID)
			}
		}
		perf.Mark("project_touch")
		if err == nil {
			// A build session that never attached is not prepared.
			err = s.AttachAmbientOnSessionCreate(ctx, req, sess.ID)
		}
		perf.Mark("ambient_attach")
		if !s.settlePreparation(ctx, sess.ID, err) {
			return
		}
		perf.Mark("persist_publish")
		if err == nil {
			outcome = "ok"
		}
	})
}

// settlePreparation ends a chat's preparation as ready, or as failed with the
// notice a person sees. It reports whether the outcome was stored.
func (s *Lifecycle) settlePreparation(ctx context.Context, sessionID string, failure error) bool {
	status := wire.SessionStatusIdle
	var hostError *wire.SessionHostError
	if failure != nil {
		slog.ErrorContext(ctx, "prepare session", "session_id", sessionID, "err", failure)
		status = wire.SessionStatusError
		notice := wire.NewSessionHostError(wire.NoticeCodeSessionPreparationFailed)
		hostError = &notice
	}
	if err := s.SessionStore.SetSessionStatusEvent(ctx, sessionID, status, hostError); err != nil {
		slog.ErrorContext(ctx, "finish session preparation", "session_id", sessionID, "err", err)
		return false
	}
	return true
}

// MaterializeSession prepares a session synchronously for blueprint launch,
// which attaches the blueprint's own workflow rather than the ambient one.
func (s *Lifecycle) MaterializeSession(
	ctx context.Context,
	req wire.CreateSessionRequest,
) (*wire.Session, error) {
	projectID := strings.TrimSpace(req.ProjectID)
	p, err := s.Projects.Get(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if len(p.Roots) > 0 {
		rootID, workspacePath, resolveErr := project.ResolveWorkspaceRoot(p, req.WorkspaceRootID)
		if resolveErr != nil {
			if errors.Is(resolveErr, project.ErrNotFound) {
				return nil, sessionstore.ErrWorkspaceRootNotFound
			}
			return nil, resolveErr
		}
		if req.WorkspaceRootID == "" {
			req.WorkspaceRootID = rootID
		}
		if err := s.prepareSessionWorkspace(ctx, p, rootID, workspacePath); err != nil {
			return nil, err
		}
	}
	moved, err := s.Projects.TouchLastOpened(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if moved {
		projectview.PublishTouch(s.Projects, s.Events, ctx, projectID)
	}

	id := uuid.NewString()
	return s.createSession(ctx, req, projectID, wire.SessionStatusIdle, SessionReservation{ID: id, Commit: func(ctx context.Context, tx *sql.Tx) error {
		return s.Workflows.Blueprints.Scaffold.BeginBlueprintLaunch(ctx, tx, id)
	}})
}

func (s *Lifecycle) DiscardMaterializedSession(ctx context.Context, sessionID string) {
	cleanupCtx := context.WithoutCancel(ctx)
	if err := s.SessionStore.Delete(cleanupCtx, sessionID); err != nil {
		slog.WarnContext(cleanupCtx, "discard incomplete session", "session_id", sessionID, "err", err)
	}
}

func (s *Lifecycle) prepareSessionWorkspace(
	ctx context.Context,
	p *project.Project,
	rootID string,
	workspacePath string,
) error {
	if workspacePath == "" {
		return nil
	}
	s.Git.WarmRepoBrief(workspacePath)
	overlay, err := project.ResolveProjectOverlay(p, rootID)
	if err != nil {
		return err
	}
	if err := overlay.CheckCompatibility(); err != nil {
		return err
	}
	if err := s.Sessions.Profiles.WarmPostureOverlayForProject(p, workspacePath); err != nil {
		return err
	}
	if s.ProjectRules == nil || !requestscope.ProjectSurfaceApplies(s.Settings, p, projectcontrib.SurfaceProjectSettings) {
		return nil
	}
	return s.ProjectRules.WarmOverlays(overlay.Paths)
}

func (s *Lifecycle) WriteSessionCreationError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case requestscope.WriteSessionModeError(s.responses, w, err):
		return
	case errors.Is(err, project.ErrNotFound):
		s.responses.Fail(w, wire.ApiErrorCodeProjectNotFound, "project not found")
	case errors.Is(err, sessionstore.ErrWorkspaceRootNotFound):
		s.responses.Fail(w, wire.ApiErrorCodeRootNotFound, "workspace folder is not attached to this project")
	case s.responses.OverlayFormatError(w, err):
		return
	default:
		s.responses.InternalError(w, r, err)
	}
}
