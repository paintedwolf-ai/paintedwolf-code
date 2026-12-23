package app

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
	var msgs []workerrecords.Message
	for before := int64(0); ; before = msgs[len(msgs)-1].Seq {
		page, err := s.records.History(ctx, actor, workerID, before, workerrecords.MaxPageMessages)
		if err != nil {
			return nil, nil, err
		}
		msgs = append(msgs, page...)
		if len(page) < workerrecords.MaxPageMessages {
			return rounds, msgs, nil
		}
	}
}

func (s appWorkerRosterSource) Reservations(_ context.Context, sessionID string) ([]api.BoardReservationEntry, error) {
	if s.reservations == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	return s.reservations(sessionID), nil
}

type appReviewSource struct {
	assignments *workflowreview.Assignments
	roots       []projectroot.RootRef
}

func (s appReviewSource) listAllBindings(ctx context.Context, runID, phase string) ([]reviewcoverage.Binding, error) {
	const pageSize = 100
	var all []reviewcoverage.Binding
	after := ""
	for {
		page, err := s.assignments.Records.ReviewBindings(ctx, runID, phase, after, pageSize)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < pageSize {
			break
		}
		next := page[len(page)-1].ID
		if next == "" || next == after {
			break
		}
		after = next
	}
	return all, nil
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
	summary, err := s.assignments.Summary(ctx, run)
	if err != nil {
		return nil, err
	}
	if summary != nil {
		rec.Revision, rec.WorkIDs, rec.Questions, rec.ReviewPrerequisite = summary.Revision, summary.WorkIDs, summary.Questions, summary.ReviewPrerequisite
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
	bindings, err := s.listAllBindings(ctx, run.ID, run.CurrentPhase)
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
	bindings, err := s.listAllBindings(ctx, run.ID, run.CurrentPhase)
	if err != nil {
		return nil, err
	}
	taskRootByID := map[string]string{}
	if s.assignments.WorkerTasks != nil {
		tasks, err := s.assignments.WorkerTasks(ctx, run.ID)
		if err != nil {
			return nil, err
		}
		for _, task := range tasks {
			if rid := strings.TrimSpace(task.WorkspaceRootID); rid != "" {
				taskRootByID[task.ID] = rid
			}
		}
	}
	out := make([]coordinationrecords.ReviewSubjectRecord, 0, len(bindings))
	for _, binding := range bindings {
		out = append(out, projectReviewBindingSubject(binding, taskRootByID, s.roots))
	}
	return out, nil
}

func projectReviewBindingSubject(
	binding reviewcoverage.Binding,
	taskRootByID map[string]string,
	roots []projectroot.RootRef,
) coordinationrecords.ReviewSubjectRecord {
	type boundPath struct {
		rootID string
		path   string
	}
	factPathsByID := map[string][]boundPath{}
	factRootless := map[string]bool{}
	var facts []coordinationrecords.ReviewSubjectFact

	appendFacts := func(src []reviewcoverage.Fact) {
		for _, f := range src {
			if len(f.Paths) == 0 {
				factRootless[f.ID] = true
				facts = append(facts, coordinationrecords.ReviewSubjectFact{
					ID:     f.ID,
					Kind:   f.Kind,
					Detail: f.Subject,
				})
				continue
			}
			bound := make([]boundPath, 0, len(f.Paths))
			for _, raw := range f.Paths {
				rid, rel := resolveReviewPathRoot(raw, f.Tasks, taskRootByID, roots)
				if rel == "" {
					continue
				}
				bound = append(bound, boundPath{rootID: rid, path: rel})
				// Path-bearing facts omit opaque Subject text so partial redaction
				// across roots cannot leak excluded-root prose.
				facts = append(facts, coordinationrecords.ReviewSubjectFact{
					ID:     f.ID,
					Kind:   f.Kind,
					RootID: rid,
					Path:   rel,
				})
			}
			factPathsByID[f.ID] = bound
		}
	}
	appendFacts(binding.Subject.Facts.Obligations)
	appendFacts(binding.Subject.Facts.Gaps)

	cand := coordinationrecords.ReviewSubjectCandidate{
		Revision: binding.Subject.Candidate.Revision,
	}
	for _, a := range binding.Subject.Candidate.Assessments {
		if paths, ok := factPathsByID[a.ID]; ok && len(paths) > 0 {
			for _, bp := range paths {
				cand.Items = append(cand.Items, coordinationrecords.ReviewCandidateItem{
					ID:          a.ID,
					Disposition: a.Disposition,
					RootID:      bp.rootID,
					Path:        bp.path,
				})
			}
			continue
		}
		if factRootless[a.ID] {
			cand.Items = append(cand.Items, coordinationrecords.ReviewCandidateItem{
				ID:          a.ID,
				Disposition: a.Disposition,
				Note:        a.Reason,
			})
		}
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

// resolveReviewPathRoot binds a review fact path to its root. A bare path
// belongs to the root every one of taskIDs ran in, or to none.
func resolveReviewPathRoot(
	raw string,
	taskIDs []string,
	taskRootByID map[string]string,
	roots []projectroot.RootRef,
) (rootID, rel string) {
	rootID, rel, bare := projectroot.BindRecordedPath(roots, raw)
	if !bare {
		return rootID, rel
	}
	var resolved string
	for _, tid := range taskIDs {
		rid := strings.TrimSpace(taskRootByID[tid])
		if rid == "" || resolved != "" && resolved != rid {
			return "", rel
		}
		resolved = rid
	}
	if _, ok := projectroot.RootRefByID(roots, resolved); !ok {
		return "", rel
	}
	return resolved, rel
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
			AdvancesAutomatically: workflowdef.PhaseHostPhaseAdvance(manifest, def.ID),
		})
	}
	return out
}
