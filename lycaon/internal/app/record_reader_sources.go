package app

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/pkg/api"
)

type appWorkerRosterSource struct {
	projectID    string
	rootSession  string
	namedWorkers func(ctx context.Context, sessionID string) ([]api.BoardWorker, error)
	tasks        *worker.TaskReads
	records      *workerrecords.Store
	reservations func(sessionID string) []api.BoardReservationEntry
}

func (b *serveBuilder) newWorkerRosterSource(projectID, rootSession string) coordinationrecords.WorkerRosterSource {
	var named func(context.Context, string) ([]api.BoardWorker, error)
	if b.boards != nil && b.boards.Snapshot != nil {
		named = b.boards.Snapshot.NamedWorkers
	}
	var tasks *worker.TaskReads
	var records *workerrecords.Store
	if b.workerRuntime != nil {
		tasks = b.workerRuntime.Tasks
		records = b.workerRuntime.Records
	}
	var reservations func(string) []api.BoardReservationEntry
	if b.sessions != nil && b.sessions.Manager != nil && b.sessions.Manager.Workers != nil && b.sessions.Manager.Workers.Workspaces != nil {
		reservations = b.sessions.Manager.Workers.Workspaces.ReservationEntries
	}
	if named == nil && tasks == nil && records == nil && reservations == nil {
		return nil
	}
	return appWorkerRosterSource{
		projectID:    projectID,
		rootSession:  strings.TrimSpace(rootSession),
		namedWorkers: named,
		tasks:        tasks,
		records:      records,
		reservations: reservations,
	}
}

func (s appWorkerRosterSource) BoardWorkers(ctx context.Context, sessionID string) ([]api.BoardWorker, error) {
	if s.namedWorkers == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	return s.namedWorkers(ctx, sessionID)
}

func (s appWorkerRosterSource) WorkerTasks(ctx context.Context, sessionID string) ([]api.WorkerTask, error) {
	if s.tasks == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	return s.tasks.ListBySession(ctx, s.projectID, sessionID)
}

func (s appWorkerRosterSource) WorkerRecords(ctx context.Context, sessionID string) ([]workerrecords.Worker, error) {
	sessionID = strings.TrimSpace(sessionID)
	if s.records == nil || sessionID == "" {
		return nil, nil
	}
	return s.records.Workers(ctx, workerrecords.Actor{
		SessionID:   sessionID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: sessionID,
	})
}

func (s appWorkerRosterSource) WorkerRounds(ctx context.Context, workerID string) ([]workerrecords.Round, []workerrecords.Message, error) {
	if s.records == nil || strings.TrimSpace(workerID) == "" || s.rootSession == "" {
		return nil, nil, nil
	}
	actor := workerrecords.Actor{SessionID: s.rootSession, Role: workerrecords.RoleCoordinator, PrincipalID: s.rootSession}
	rounds, err := s.records.Rounds(ctx, actor, workerID)
	if err != nil {
		return nil, nil, err
	}
	msgs, err := s.records.History(ctx, actor, workerID, 0, 200)
	if err != nil {
		return rounds, nil, err
	}
	return rounds, msgs, nil
}

func (s appWorkerRosterSource) Reservations(_ context.Context, sessionID string) ([]api.BoardReservationEntry, error) {
	if s.reservations == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	return s.reservations(sessionID), nil
}

type appOverlaySource struct {
	projectID    string
	activeRootID string
	mergePlan    func(ctx context.Context, sessionID string, tasks []api.WorkerTask) *api.OverlayMergePlan
	tasks        *worker.TaskReads
	records      *workerrecords.Store
}

func (b *serveBuilder) newOverlaySource(tctx tools.ToolContext) coordinationrecords.OverlaySource {
	if b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.Promotion == nil {
		return nil
	}
	if b.workerRuntime == nil || b.workerRuntime.Tasks == nil {
		return nil
	}
	return appOverlaySource{
		projectID:    tctx.Identity.ProjectID,
		activeRootID: strings.TrimSpace(tctx.Source.ActiveRootID),
		mergePlan:    b.sessions.Manager.Promotion.MergePlan(),
		tasks:        b.workerRuntime.Tasks,
		records:      b.workerRuntime.Records,
	}
}

func (s appOverlaySource) OverlayPaths(ctx context.Context, sessionID string) ([]coordinationrecords.OverlayPathEntry, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || s.mergePlan == nil || s.tasks == nil {
		return nil, nil
	}
	tasks, err := s.tasks.ListBySession(ctx, s.projectID, sessionID)
	if err != nil {
		return nil, err
	}
	plan := s.mergePlan(ctx, sessionID, tasks)
	if plan == nil || len(plan.Entries) == 0 {
		return nil, nil
	}

	taskByHandle := make(map[string]api.WorkerTask, len(tasks))
	for _, t := range tasks {
		if h := strings.TrimSpace(t.ResultHandle); h != "" {
			taskByHandle[h] = t
		}
	}
	workerIDByName := make(map[string]string)
	if s.records != nil {
		if recs, recErr := s.records.Workers(ctx, workerrecords.Actor{
			SessionID:   sessionID,
			Role:        workerrecords.RoleCoordinator,
			PrincipalID: sessionID,
		}); recErr == nil {
			for _, rec := range recs {
				if name := strings.TrimSpace(rec.Name); name != "" {
					workerIDByName[name] = rec.ID
				}
			}
		}
	}

	var out []coordinationrecords.OverlayPathEntry
	for _, entry := range plan.Entries {
		overlayID := strings.TrimSpace(entry.OverlayID)
		if overlayID == "" {
			continue
		}
		task, hasTask := taskByHandle[overlayID]
		workerID := workerIDByName[strings.TrimSpace(entry.Worker)]
		if workerID == "" && hasTask && s.records != nil {
			if round, ok, roundErr := s.records.RoundByJob(ctx, task.ID); roundErr == nil && ok {
				workerID = strings.TrimSpace(round.WorkerID)
			}
		}
		if workerID == "" {
			continue
		}
		rootID := strings.TrimSpace(task.WorkspaceRootID)
		if rootID == "" {
			rootID = s.activeRootID
		}
		for _, p := range entry.ChangedPaths {
			out = append(out, coordinationrecords.OverlayPathEntry{
				OverlayID:  overlayID,
				WorkerID:   workerID,
				RootID:     rootID,
				Path:       p,
				ChangeKind: "modified",
				Complete:   !entry.PreviewStale,
			})
		}
	}
	return out, nil
}

type appReviewSource struct {
	assignments  *workflowreview.Assignments
	activeRootID string
}

func (s appReviewSource) Runs(ctx context.Context, sessionID string) ([]coordinationrecords.ReviewRunRecord, error) {
	if s.assignments == nil || s.assignments.Runs == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	run, err := s.assignments.Runs.ActiveBySession(ctx, sessionID)
	if err != nil || run == nil {
		return nil, err
	}
	rec := coordinationrecords.ReviewRunRecord{
		RunID: run.ID,
		Phase: run.CurrentPhase,
	}
	if s.assignments.Resolver != nil && s.assignments.Coverage != nil {
		if manifest, mErr := s.assignments.Resolver.ForRun(ctx, run); mErr == nil {
			if phase, ok := manifest.PhaseByID(run.CurrentPhase); ok && phase.ReviewLoop != nil {
				if facts, fErr := s.assignments.Coverage.CoverageFacts(ctx, run, manifest); fErr == nil {
					rec.Revision = facts.Revision
				}
			}
		}
	}
	return []coordinationrecords.ReviewRunRecord{rec}, nil
}

func (s appReviewSource) Assignments(ctx context.Context, sessionID string) ([]coordinationrecords.ReviewAssignmentRecord, error) {
	if s.assignments == nil || s.assignments.Runs == nil || s.assignments.Records == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	run, err := s.assignments.Runs.ActiveBySession(ctx, sessionID)
	if err != nil || run == nil {
		return nil, err
	}
	bindings, err := s.assignments.Records.ReviewBindings(ctx, run.ID, run.CurrentPhase, "", 100)
	if err != nil {
		return nil, err
	}
	out := make([]coordinationrecords.ReviewAssignmentRecord, 0, len(bindings))
	for _, binding := range bindings {
		out = append(out, coordinationrecords.ReviewAssignmentRecord{
			AssignmentID:      binding.ID,
			RunID:             binding.RunID,
			WorkID:            binding.WorkID,
			Agent:             binding.Agent,
			Purpose:           string(binding.Purpose),
			JobStatus:         binding.JobStatus,
			Revision:          binding.Subject.Facts.Revision,
			PredecessorJobIDs: binding.PredecessorJobs,
		})
	}
	return out, nil
}

func (s appReviewSource) Subjects(ctx context.Context, sessionID string) ([]coordinationrecords.ReviewSubjectRecord, error) {
	if s.assignments == nil || s.assignments.Runs == nil || s.assignments.Records == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	run, err := s.assignments.Runs.ActiveBySession(ctx, sessionID)
	if err != nil || run == nil {
		return nil, err
	}
	bindings, err := s.assignments.Records.ReviewBindings(ctx, run.ID, run.CurrentPhase, "", 100)
	if err != nil {
		return nil, err
	}
	out := make([]coordinationrecords.ReviewSubjectRecord, 0, len(bindings))
	for _, binding := range bindings {
		out = append(out, projectReviewBindingSubject(binding, s.activeRootID))
	}
	return out, nil
}

func projectReviewBindingSubject(binding reviewcoverage.Binding, activeRootID string) coordinationrecords.ReviewSubjectRecord {
	var facts []coordinationrecords.ReviewSubjectFact
	appendFacts := func(src []reviewcoverage.Fact) {
		for _, f := range src {
			if len(f.Paths) == 0 {
				facts = append(facts, coordinationrecords.ReviewSubjectFact{
					ID:     f.ID,
					Kind:   f.Kind,
					Detail: f.Subject,
				})
				continue
			}
			for _, p := range f.Paths {
				facts = append(facts, coordinationrecords.ReviewSubjectFact{
					ID:     f.ID,
					Kind:   f.Kind,
					RootID: activeRootID,
					Path:   p,
					Detail: f.Subject,
				})
			}
		}
	}
	appendFacts(binding.Subject.Facts.Obligations)
	appendFacts(binding.Subject.Facts.Gaps)

	cand := coordinationrecords.ReviewSubjectCandidate{
		Summary: binding.Subject.Candidate.Revision,
	}
	return coordinationrecords.ReviewSubjectRecord{
		AssignmentID:     binding.ID,
		RunID:            binding.RunID,
		JobID:            binding.ID,
		Purpose:          string(binding.Purpose),
		CoverageRequired: binding.CoverageRequired,
		Revision:         binding.Subject.Facts.Revision,
		Facts:            facts,
		Candidate:        cand,
	}
}

type appWorkflowRunSource struct {
	store interface {
		ActiveBySession(context.Context, string) (*api.WorkflowRun, error)
		Get(context.Context, string) (*api.WorkflowRun, error)
	}
	resolver *workflowcatalog.Resolver
}

func (s appWorkflowRunSource) Runs(ctx context.Context, sessionID string) ([]api.WorkflowRun, error) {
	if s.store == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	run, err := s.store.ActiveBySession(ctx, sessionID)
	if err != nil || run == nil {
		return nil, err
	}
	return []api.WorkflowRun{*run}, nil
}

func (s appWorkflowRunSource) Phases(ctx context.Context, runID string) ([]coordinationrecords.WorkflowPhaseRecord, error) {
	if s.store == nil || s.resolver == nil || strings.TrimSpace(runID) == "" {
		return nil, nil
	}
	run, err := s.store.Get(ctx, runID)
	if err != nil || run == nil {
		return nil, err
	}
	manifest, err := s.resolver.ForRun(ctx, run)
	if err != nil {
		return nil, err
	}
	return projectManifestPhases(run, manifest), nil
}

func projectManifestPhases(run *api.WorkflowRun, manifest workflowdef.Manifest) []coordinationrecords.WorkflowPhaseRecord {
	if run == nil || len(manifest.PhaseDefs) == 0 {
		return nil
	}
	out := make([]coordinationrecords.WorkflowPhaseRecord, 0, len(manifest.PhaseDefs))
	for idx, def := range manifest.PhaseDefs {
		nextPhase, _ := manifest.NextPhase(def.ID)
		out = append(out, coordinationrecords.WorkflowPhaseRecord{
			RunID:                 run.ID,
			PhaseID:               def.ID,
			Ordinal:               int64(idx + 1),
			IsCurrent:             def.ID == run.CurrentPhase,
			Terminal:              def.Terminal,
			NextPhase:             nextPhase,
			HumanApproval:         def.HumanApproval != nil,
			AdvancesAutomatically: def.AdvanceWhenGateMet == workflowdef.AdvanceWhenGateMetAuto,
		})
	}
	return out
}
