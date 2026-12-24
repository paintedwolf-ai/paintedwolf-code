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
	// A cancellation belongs to the project and outlives the window that asked for it.
	ctx := context.WithoutCancel(r.Context())
	p, err := s.PromotionEngine().Cancel(ctx, id)
	if err != nil {
		s.responses.ProjectRegistryError(w, r, err)
		return
	}
	s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, p)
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
		return
	}
	quiescent, err := s.Sessions.ProjectControl.ProjectPromoteQuiescent(ctx, projectID)
	if err == nil && !quiescent {
		return
	}
	promoted, execErr := s.executeDraftPromote(ctx, projectID, p.Promotion.DestinationPath, p.Promotion.InitGit)
	if execErr != nil {
		logStoppedPromotion(ctx, projectID, execErr)
		if current, loadErr := s.Registry.Get(ctx, projectID); loadErr == nil {
			s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, current)
		}
		return
	}
	s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, promoted)
}

func logStoppedPromotion(ctx context.Context, projectID string, err error) {
	var stepErr *project.PromotionStepError
	if errors.As(err, &stepErr) {
		slog.ErrorContext(ctx, "project promotion stopped", "project_id", projectID, "phase", stepErr.Phase, "recovery_code", stepErr.Code, "err", err)
		return
	}
	slog.WarnContext(ctx, "project promotion deferred", "project_id", projectID, "err", err)
}

// executeDraftPromote runs the promotion of a quiescent project, or leaves it to
// run once the project is free. An error that left no recovery code of its own
// marks the promotion interrupted.
func (s *Promotion) executeDraftPromote(ctx context.Context, id, destPath string, initGit bool) (_ *project.Project, err error) {
	later := func() {
		s.background.Go(ctx, func(ctx context.Context) { s.TryRunPromotion(ctx, id) })
	}
	if gateErr := s.MutationGate.BeginMutationOrLater(id, later); gateErr != nil {
		return nil, gateErr
	}
	defer s.MutationGate.EndMutation(id)
	s.Registry.SetPromotionInterrupted(id, false)
	defer func() {
		_, confined := project.ClassifyPromotionRecoveryError(err)
		s.Registry.SetPromotionInterrupted(id, err != nil && !confined)
	}()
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
		if runErr != nil {
			if stepErr, recoverable := project.ClassifyPromotionRecoveryError(runErr); recoverable {
				logStoppedPromotion(ctx, promotion.ProjectID, runErr)
				if stepErr != nil {
					if current, loadErr := s.Registry.Get(ctx, promotion.ProjectID); loadErr == nil {
						s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, current)
					}
				}
				continue
			}
			recoveryErr = errors.Join(recoveryErr, fmt.Errorf("project %s: %w", promotion.ProjectID, runErr))
			continue
		}
		s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, p)
	}
	if recoveryErr != nil {
		return recoveryErr
	}
	return s.Roots.ScanCadence.ReconcileDraftRoots(ctx, enginepaths.DraftsRootUnder(s.Roots.DataDir), s.Roots.rootStillAttached)
}
