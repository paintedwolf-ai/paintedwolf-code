package projectadmin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Promotion) HandleCancelProjectPromotion(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if _, ok := s.Projects.requireProject(w, r, id); !ok {
		return
	}
	release := s.Projects.beginProjectMutation(w, r, id)
	if release == nil {
		return
	}
	defer release()
	p, err := s.PromotionEngine().Cancel(r.Context(), id)
	if err != nil {
		s.responses.ProjectRegistryError(w, r, err)
		return
	}
	s.Projects.publishProjectLifecycleEvent(r.Context(), wire.ProjectEventUpdated, p)
	w.WriteHeader(http.StatusNoContent)
}

// TryRunPromotion resumes a durable save-to-folder when the project is quiescent.
func (s *Promotion) TryRunPromotion(ctx context.Context, projectID string) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return
	}
	p, err := s.Registry.Get(ctx, projectID)
	if err != nil || p == nil {
		return
	}
	if p.Promotion == nil {
		if p.PromotionResidual != nil {
			if cleared, changed, clearErr := s.Registry.ClearPromotionResidual(ctx, projectID); clearErr == nil && changed && cleared != nil {
				s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, cleared)
			}
		}
		return
	}
	quiescent, err := s.Sessions.ProjectControl.ProjectPromoteQuiescent(ctx, projectID)
	if err != nil || !quiescent {
		return
	}
	promoted, execErr := s.executeDraftPromote(ctx, projectID, p.Promotion.DestinationPath, p.Promotion.InitGit)
	if execErr != nil {
		if current, loadErr := s.Registry.Get(ctx, projectID); loadErr == nil {
			s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, current)
		}
		return
	}
	s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, promoted)
}

func (s *Promotion) executeDraftPromote(ctx context.Context, id, destPath string, initGit bool) (*project.Project, error) {
	if gateErr := s.MutationGate.BeginMutation(id); gateErr != nil {
		return nil, gateErr
	}
	defer s.MutationGate.EndMutation(id)
	quiescent, err := s.Sessions.ProjectControl.ProjectPromoteQuiescent(ctx, id)
	if err != nil {
		return nil, err
	}
	if !quiescent {
		return nil, project.ErrProjectBusy
	}
	before, err := s.Registry.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	engine := s.PromotionEngine()
	if before.Promotion == nil {
		if _, err := engine.Create(ctx, id, destPath, initGit); err != nil {
			return nil, err
		}
	} else if !project.SamePath(before.Promotion.DestinationPath, destPath) || before.Promotion.InitGit != initGit {
		return nil, project.ErrPromotionConflict
	}
	sourcePath := project.AttachedPrimaryPath(before)
	if before.Promotion != nil {
		sourcePath = before.Promotion.SourcePath
	}
	p, err := engine.Run(ctx, id)
	if err != nil {
		return nil, err
	}
	if s.sourceViews != nil {
		s.sourceViews.InvalidateProjectSourceViews(id)
	}
	s.Roots.releaseUnattachedSourceRoots(ctx, []string{sourcePath})
	s.Roots.afterRootAttached(ctx, id, project.AttachedPrimaryPath(p))
	s.Verification.detectVerifyAsync(ctx, id)
	s.Sessions.Chats.ReopenOrientation(ctx, id, s.Roots.Sessions.Coordinator.Runtime.Board())
	return p, nil
}

func (s *Promotion) PromotionEngine() *project.PromotionEngine {
	return project.NewPromotionEngine(s.Registry, func(ctx context.Context, path string) error {
		return s.Git.Manager().Init(ctx, path)
	})
}

// RecoverPromotions resumes every durable promotion intent during boot. A
// per-project step failure or recoverable busy/contention state stays confined
// to its project and does not stop boot; structural store failures propagate.
func (s *Promotion) RecoverPromotions(ctx context.Context) error {
	promotions, err := s.Registry.ListPromotions(ctx)
	if err != nil {
		return err
	}
	var recoveryErr error
	for _, promotion := range promotions {
		p, runErr := s.executeDraftPromote(ctx, promotion.ProjectID, promotion.DestinationPath, promotion.InitGit)
		var stepErr *project.PromotionStepError
		if errors.As(runErr, &stepErr) {
			slog.ErrorContext(ctx, "project promotion recovery stopped", "project_id", promotion.ProjectID, "phase", stepErr.Phase, "recovery_code", stepErr.Code, "err", stepErr.Err)
			if current, loadErr := s.Registry.Get(ctx, promotion.ProjectID); loadErr == nil {
				s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, current)
			}
			continue
		}
		if isRecoverablePromotionDeferral(runErr) {
			slog.WarnContext(ctx, "project promotion recovery deferred", "project_id", promotion.ProjectID, "err", runErr)
			continue
		}
		if runErr != nil {
			recoveryErr = errors.Join(recoveryErr, fmt.Errorf("project %s: %w", promotion.ProjectID, runErr))
			continue
		}
		s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, p)
	}
	if recoveryErr != nil {
		return recoveryErr
	}
	if err := s.reconcilePromotionResiduals(ctx); err != nil {
		return err
	}
	return s.Roots.ScanCadence.ReconcileDraftRoots(ctx, enginepaths.DraftsRootUnder(s.Roots.DataDir), s.Roots.rootStillAttached)
}

func isRecoverablePromotionDeferral(err error) bool {
	if err == nil {
		return false
	}
	return isWhollyRecoverableDeferral(err)
}

func isWhollyRecoverableDeferral(err error) bool {
	if err == nil {
		return true
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		parts := multi.Unwrap()
		if len(parts) == 0 {
			return false
		}
		for _, part := range parts {
			if !isWhollyRecoverableDeferral(part) {
				return false
			}
		}
		return true
	}
	if inner := errors.Unwrap(err); inner != nil {
		return isWhollyRecoverableDeferral(inner)
	}
	return errors.Is(err, project.ErrProjectBusy) ||
		errors.Is(err, project.ErrMutationInProgress) ||
		errors.Is(err, project.ErrPromotionConflict) ||
		errors.Is(err, project.ErrNotFound) ||
		errors.Is(err, project.ErrPromotionNotFound)
}

func (s *Promotion) reconcilePromotionResiduals(ctx context.Context) error {
	projects, err := s.Registry.List(ctx)
	if err != nil {
		return err
	}
	var storeErr error
	for i := range projects {
		if projects[i].Promotion != nil || projects[i].PromotionResidual == nil {
			continue
		}
		cleared, changed, clearErr := s.Registry.ClearPromotionResidual(ctx, projects[i].ID)
		if errors.Is(clearErr, project.ErrPromotionResidualUnverified) || errors.Is(clearErr, project.ErrNotFound) {
			slog.WarnContext(ctx, "project promotion residual could not be verified", "project_id", projects[i].ID, "err", clearErr)
			continue
		}
		if clearErr != nil {
			storeErr = errors.Join(storeErr, fmt.Errorf("project %s residual: %w", projects[i].ID, clearErr))
			continue
		}
		if changed && cleared != nil {
			s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, cleared)
		}
	}
	return storeErr
}
