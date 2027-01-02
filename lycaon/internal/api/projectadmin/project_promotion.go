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
	// A cancellation belongs to the project and outlives the window that asked for it.
	ctx := context.WithoutCancel(r.Context())
	p, err := s.cancelPromotion(ctx, id)
	if err != nil {
		if errors.Is(err, project.ErrMutationInProgress) || errors.Is(err, project.ErrProjectBusy) {
			s.Projects.writeMutationGateError(w, r, err)
			return
		}
		s.responses.ProjectRegistryError(w, r, err)
		return
	}
	s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, p)
	w.WriteHeader(http.StatusNoContent)
}

// TryRunPromotion goes on with the project's save, if it has one, once the project
// is free. The save runs in the server's background: it outlives what asked for it
// and stops with the engine.
func (s *Promotion) TryRunPromotion(ctx context.Context, projectID string) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return
	}
	s.background.Go(ctx, func(ctx context.Context) {
		if p, err := s.Registry.Get(ctx, projectID); err == nil && p.Promotion == nil {
			return
		}
		_, _, _ = s.runPromotion(ctx, projectID, nil)
	})
}

type draftPromoteOutcome int

const (
	draftPromoteNone draftPromoteOutcome = iota
	draftPromoteSaved
	draftPromoteCanceled
)

type promotionExpectation struct {
	promotionID string
	destPath    string
	initGit     bool
}

func (e *promotionExpectation) matches(p *project.Promotion) bool {
	if p == nil {
		return false
	}
	if e.promotionID != "" && p.ID != e.promotionID {
		return false
	}
	return project.SamePath(p.DestinationPath, e.destPath) && p.InitGit == e.initGit
}

// runPromotion runs the project's save, reports where it is then, and returns the
// project as it is then beside the typed outcome and error of a save that did not finish.
func (s *Promotion) runPromotion(ctx context.Context, projectID string, expected *promotionExpectation) (*project.Project, draftPromoteOutcome, error) {
	p, outcome, err := s.executeDraftPromote(ctx, projectID, expected)
	if err != nil {
		logStoppedPromotion(ctx, projectID, err)
		var readErr error
		if p, readErr = s.Registry.Get(context.WithoutCancel(ctx), projectID); readErr != nil {
			slog.WarnContext(ctx, "project promotion ended without a report", "project_id", projectID, "err", readErr)
			return nil, draftPromoteNone, err
		}
		if !errors.Is(err, project.ErrPromotionConflict) {
			s.Projects.publishTransientProjectLifecycleEvent(context.WithoutCancel(ctx), wire.ProjectEventUpdated, p)
		}
		return p, outcome, err
	}
	s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, p)
	return p, outcome, err
}

func logStoppedPromotion(ctx context.Context, projectID string, err error) {
	var stepErr *project.PromotionStepError
	switch {
	case errors.As(err, &stepErr):
		slog.ErrorContext(ctx, "project promotion stopped", "project_id", projectID, "phase", stepErr.Phase, "recovery_code", stepErr.Code, "err", err)
	case errors.Is(err, project.ErrProjectBusy), errors.Is(err, project.ErrMutationInProgress):
		slog.InfoContext(ctx, "project promotion waits", "project_id", projectID, "err", err)
	default:
		slog.WarnContext(ctx, "project promotion ended", "project_id", projectID, "err", err)
	}
}

// executeDraftPromote runs the stored promotion of a free project. While the
// project is in use it records what the promotion waits for; whatever ends that
// use calls TryRunPromotion. Once cancel is requested, no wait to save exists
// and the cancellation runs without waiting for active work.
func (s *Promotion) executeDraftPromote(ctx context.Context, id string, expected *promotionExpectation) (_ *project.Project, _ draftPromoteOutcome, err error) {
	before, err := s.Registry.Get(ctx, id)
	if err != nil {
		if project.PromotionStoreFailed(err) {
			s.Registry.SetPromotionOutcome(id, project.PromotionOutcome{StoreFailed: true})
		}
		return nil, draftPromoteNone, err
	}
	if before.Promotion == nil {
		if expected != nil && expected.promotionID != "" {
			if before.IsDraft {
				return before, draftPromoteCanceled, nil
			}
			return before, draftPromoteSaved, nil
		}
		return nil, draftPromoteNone, fmt.Errorf("%w: %s", project.ErrPromotionNotFound, id)
	}
	if expected != nil && !expected.matches(before.Promotion) {
		return nil, draftPromoteNone, project.ErrPromotionConflict
	}
	if before.Promotion.CancelRequested {
		p, err := s.cancelPromotion(ctx, id)
		if err != nil {
			return nil, draftPromoteNone, err
		}
		return p, draftPromoteCanceled, nil
	}
	inUse, waitErr := s.Sessions.ProjectControl.PromotionWaitsFor(ctx, id)
	if waitErr != nil || inUse == project.PromotionWaitNone {
		inUse = project.PromotionWaitInUse
	}
	if gateErr := s.MutationGate.BeginMutationOrLater(id, func(refusal error) func() {
		if errors.Is(refusal, project.ErrProjectBusy) {
			s.Registry.SetPromotionOutcome(id, project.PromotionOutcome{WaitingFor: inUse})
		}
		return func() { s.TryRunPromotion(ctx, id) }
	}); gateErr != nil {
		return nil, draftPromoteNone, gateErr
	}
	defer s.MutationGate.EndMutation(id)
	before, err = s.Registry.Get(ctx, id)
	if err != nil {
		if project.PromotionStoreFailed(err) {
			s.Registry.SetPromotionOutcome(id, project.PromotionOutcome{StoreFailed: true})
		}
		return nil, draftPromoteNone, err
	}
	if before.Promotion == nil {
		if expected != nil && expected.promotionID != "" {
			if before.IsDraft {
				return before, draftPromoteCanceled, nil
			}
			return before, draftPromoteSaved, nil
		}
		return nil, draftPromoteNone, fmt.Errorf("%w: %s", project.ErrPromotionNotFound, id)
	}
	if expected != nil && !expected.matches(before.Promotion) {
		return nil, draftPromoteNone, project.ErrPromotionConflict
	}
	var outcome project.PromotionOutcome
	defer func() {
		outcome.StoreFailed = project.PromotionStoreFailed(err)
		s.Registry.SetPromotionOutcome(id, outcome)
	}()
	if before.Promotion.CancelRequested {
		p, err := s.cancelPromotionLocked(ctx, id)
		if err != nil {
			return nil, draftPromoteNone, err
		}
		return p, draftPromoteCanceled, nil
	}
	outcome.WaitingFor, err = s.Sessions.ProjectControl.PromotionWaitsFor(ctx, id)
	if err != nil {
		return nil, draftPromoteNone, err
	}
	if outcome.WaitingFor != project.PromotionWaitNone {
		return nil, draftPromoteNone, project.ErrProjectBusy
	}
	s.Registry.SetPromotionOutcome(id, outcome)
	p, err := s.PromotionEngine().Run(ctx, id)
	if err != nil {
		return nil, draftPromoteNone, err
	}
	if p.IsDraft {
		return p, draftPromoteCanceled, nil
	}
	if s.sourceViews != nil {
		s.sourceViews.InvalidateProjectSourceViews(id)
	}
	s.Roots.releaseUnattachedSourceRoots(ctx, []string{before.Promotion.SourcePath})
	s.Roots.afterRootAttached(ctx, id, project.AttachedPrimaryPath(p))
	s.Verification.detectVerifyAsync(ctx, id)
	s.Sessions.Chats.ReopenOrientation(ctx, id, s.Roots.Sessions.Coordinator.Runtime.Board())
	return p, draftPromoteSaved, nil
}

// cancelPromotion acquires a draining mutation lock (so active work does not
// block cancellation) and runs cancelPromotionLocked.
func (s *Promotion) cancelPromotion(ctx context.Context, id string) (*project.Project, error) {
	if _, err := s.MutationGate.BeginDrainingMutation(id); err != nil {
		return nil, err
	}
	defer s.MutationGate.EndMutation(id)
	return s.cancelPromotionLocked(ctx, id)
}

// cancelPromotionLocked runs the stored cancellation while the caller holds the
// project's mutation lock, recording store failures and never a wait.
func (s *Promotion) cancelPromotionLocked(ctx context.Context, id string) (_ *project.Project, err error) {
	var outcome project.PromotionOutcome
	defer func() {
		outcome.StoreFailed = project.PromotionStoreFailed(err)
		s.Registry.SetPromotionOutcome(id, outcome)
	}()
	s.Registry.SetPromotionOutcome(id, outcome)
	return s.PromotionEngine().Cancel(ctx, id)
}

func (s *Promotion) PromotionEngine() *project.PromotionEngine {
	return project.NewPromotionEngine(s.Registry, func(ctx context.Context, path string) error {
		return s.Git.Manager().Init(ctx, path)
	})
}

// RecoverPromotions resumes every durable promotion intent during boot. A
// per-project step failure, a project that cannot be read, or recoverable
// busy/contention state stays confined to its project and does not stop boot;
// structural store failures propagate.
func (s *Promotion) RecoverPromotions(ctx context.Context) error {
	promoting, err := s.Registry.PromotingProjects(ctx)
	if err != nil {
		return err
	}
	var recoveryErr error
	for _, projectID := range promoting {
		if _, _, runErr := s.runPromotion(ctx, projectID, nil); runErr != nil {
			if _, confined := project.ClassifyPromotionRecoveryError(runErr); !confined {
				recoveryErr = errors.Join(recoveryErr, fmt.Errorf("project %s: %w", projectID, runErr))
			}
		}
	}
	if recoveryErr != nil {
		return recoveryErr
	}
	return s.Roots.ScanCadence.ReconcileDraftRoots(ctx, enginepaths.DraftsRootUnder(s.Roots.DataDir), s.Roots.rootAttached)
}
