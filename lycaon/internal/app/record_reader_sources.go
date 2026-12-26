package app

import (
	"context"
	"errors"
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
	"github.com/lycaon/lycaon/internal/workerroster"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/pkg/api"
)

type appWorkerRosterSource struct {
	projectID    string
	namedWorkers func(ctx context.Context, sessionID string) ([]api.BoardWorker, error)
	boardWorker  func(ctx context.Context, sessionID, workerID string) (api.BoardWorker, bool, error)
	workerRecord func(ctx context.Context, sessionID, workerID string) (workerroster.WorkerRecord, bool, error)
	allWorkers   func(ctx context.Context, sessionID string) ([]workerroster.WorkerRecord, error)
	tasks        *worker.TaskReads
	records      *workerrecords.Store
	reservations func(ctx context.Context, sessionID string) ([]api.BoardReservationEntry, error)
}

func (r recordReaders) newWorkerRosterSource(projectID string) coordinationrecords.WorkerRosterSource {
	var named func(context.Context, string) ([]api.BoardWorker, error)
	var boardWorker func(context.Context, string, string) (api.BoardWorker, bool, error)
	var workerRecord func(context.Context, string, string) (workerroster.WorkerRecord, bool, error)
	var allWorkers func(context.Context, string) ([]workerroster.WorkerRecord, error)
	if r.boards != nil {
		if r.boards.Snapshot != nil {
			named = r.boards.Snapshot.NamedWorkers
		}
		boardWorker = r.boards.BoardWorker
		workerRecord = r.boards.WorkerRecord
		allWorkers = r.boards.AllWorkerRecords
	}
	var tasks *worker.TaskReads
	var records *workerrecords.Store
	if r.workers != nil {
		tasks = r.workers.Tasks
		records = r.workers.Records
	}
	var reservations func(context.Context, string) ([]api.BoardReservationEntry, error)
	if r.sessions != nil && r.sessions.Manager != nil && r.sessions.Manager.Workers != nil && r.sessions.Manager.Workers.Workspaces != nil {
		reservations = r.sessions.Manager.Workers.Workspaces.Reservations
	}
	if named == nil && boardWorker == nil && workerRecord == nil && allWorkers == nil && tasks == nil && records == nil && reservations == nil {
		return nil
	}
	return appWorkerRosterSource{
		projectID:    projectID,
		namedWorkers: named,
		boardWorker:  boardWorker,
		workerRecord: workerRecord,
		allWorkers:   allWorkers,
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

func (s appWorkerRosterSource) BoardWorker(ctx context.Context, sessionID, workerID string) (api.BoardWorker, bool, error) {
	if s.boardWorker == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(workerID) == "" {
		return api.BoardWorker{}, false, nil
	}
	return s.boardWorker(ctx, sessionID, workerID)
}

func (s appWorkerRosterSource) WorkerStates(ctx context.Context, sessionID string) ([]coordinationrecords.WorkerStateRecord, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	if s.allWorkers == nil {
		return nil, errors.New("worker state source unavailable")
	}
	rows, err := s.allWorkers(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]coordinationrecords.WorkerStateRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, coordinationrecords.WorkerStateRecord{
			Worker: r.Worker,
			Board:  r.Board,
		})
	}
	return out, nil
}

func (s appWorkerRosterSource) WorkerState(ctx context.Context, sessionID, workerID string) (coordinationrecords.WorkerStateRecord, bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	workerID = strings.TrimSpace(workerID)
	if sessionID == "" || workerID == "" {
		return coordinationrecords.WorkerStateRecord{}, false, nil
	}
	if s.workerRecord == nil {
		return coordinationrecords.WorkerStateRecord{}, false, errors.New("worker state source unavailable")
	}
	rec, ok, err := s.workerRecord(ctx, sessionID, workerID)
	if err != nil || !ok {
		return coordinationrecords.WorkerStateRecord{}, false, err
	}
	return coordinationrecords.WorkerStateRecord{
		Worker: rec.Worker,
		Board:  rec.Board,
	}, true, nil
}

func (s appWorkerRosterSource) WorkerTasks(ctx context.Context, sessionID string) ([]api.WorkerTask, error) {
	if s.tasks == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	return s.tasks.ListBySession(ctx, s.projectID, sessionID)
}

func (s appWorkerRosterSource) WorkerTasksForWorker(ctx context.Context, parentSessionID, workerID string) ([]api.WorkerTask, error) {
	if s.tasks == nil || strings.TrimSpace(parentSessionID) == "" || strings.TrimSpace(workerID) == "" {
		return nil, nil
	}
	return s.tasks.ListByWorker(ctx, s.projectID, parentSessionID, workerID)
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

func (s appWorkerRosterSource) WorkerRecord(ctx context.Context, sessionID, workerID string) (workerrecords.Worker, bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	workerID = strings.TrimSpace(workerID)
	if s.records == nil || sessionID == "" || workerID == "" {
		return workerrecords.Worker{}, false, nil
	}
	w, err := s.records.Worker(ctx, workerrecords.Actor{
		SessionID:   sessionID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: sessionID,
	}, workerID)
	if errors.Is(err, workerrecords.ErrWorkerNotFound) {
		return workerrecords.Worker{}, false, nil
	}
	if err != nil {
		return workerrecords.Worker{}, false, err
	}
	return w, true, nil
}

func (s appWorkerRosterSource) WorkerRounds(ctx context.Context, actor workerrecords.Actor, workerID string) (workerrecords.WorkerSnapshot, error) {
	if s.records == nil || strings.TrimSpace(workerID) == "" || strings.TrimSpace(actor.SessionID) == "" {
		return workerrecords.WorkerSnapshot{}, nil
	}
	return s.records.WorkerSnapshot(ctx, actor, workerID)
}

func (s appWorkerRosterSource) WorkerMessageCounts(ctx context.Context, actor workerrecords.Actor, workerID string) (workerrecords.MessageCounts, error) {
	if s.records == nil || strings.TrimSpace(workerID) == "" || strings.TrimSpace(actor.SessionID) == "" {
		return workerrecords.MessageCounts{}, nil
	}
	return s.records.MessageCounts(ctx, actor, workerID)
}

func (s appWorkerRosterSource) Reservations(ctx context.Context, sessionID string) ([]api.BoardReservationEntry, error) {
	if s.reservations == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	return s.reservations(ctx, sessionID)
}

type checkpointManifestLoader interface {
	LoadManifest(checkpointID string) (checkpoint.Manifest, error)
}

type appOverlaySource struct {
	projectID          string
	isWorker           bool
	workerID           string
	childSessionID     string
	mergePlan          func(ctx context.Context, sessionID string, tasks []api.WorkerTask) (*api.OverlayMergePlan, error)
	mergePlanForWorker func(ctx context.Context, sessionID, workerID string, tasks []api.WorkerTask) (*api.OverlayMergePlan, error)
	tasks              *worker.TaskReads
	records            *workerrecords.Store
	checkpoints        checkpointManifestLoader
}

func (r recordReaders) newOverlaySource(tctx tools.ToolContext, top recordrelations.Topology) coordinationrecords.OverlaySource {
	if r.sessions == nil || r.sessions.Manager == nil || r.sessions.Manager.Promotion == nil {
		return nil
	}
	if r.workers == nil || r.workers.Tasks == nil || r.workers.Records == nil {
		return nil
	}
	var checkpoints checkpointManifestLoader
	if r.workers.Recovery != nil && r.workers.Recovery.CheckpointStore() != nil {
		checkpoints = r.workers.Recovery.CheckpointStore()
	}
	return appOverlaySource{
		projectID:          tctx.Identity.ProjectID,
		isWorker:           top.IsWorker,
		workerID:           top.WorkerID,
		childSessionID:     top.SessionID,
		mergePlan:          r.sessions.Manager.Promotion.MergePlan(),
		mergePlanForWorker: r.sessions.Manager.Promotion.MergePlanForWorker(),
		tasks:              r.workers.Tasks,
		records:            r.workers.Records,
		checkpoints:        checkpoints,
	}
}

func (s appOverlaySource) resolveOverlayMergePlan(ctx context.Context, sessionID string, scopeToSelf bool, tasks []api.WorkerTask) (*api.OverlayMergePlan, error) {
	if scopeToSelf {
		if s.mergePlanForWorker == nil {
			return nil, &coordinationrecords.OverlayDataUnavailableError{
				OverlayID: s.workerID,
				Stage:     "merge_plan",
				Cause:     errors.New("worker merge plan source unavailable"),
			}
		}
		plan, err := s.mergePlanForWorker(ctx, sessionID, s.workerID, tasks)
		if err != nil {
			return nil, &coordinationrecords.OverlayDataUnavailableError{
				OverlayID: s.workerID,
				Stage:     "merge_plan",
				Cause:     err,
			}
		}
		return plan, nil
	}
	if s.mergePlan == nil {
		return nil, &coordinationrecords.OverlayDataUnavailableError{
			OverlayID: sessionID,
			Stage:     "merge_plan",
			Cause:     errors.New("session merge plan source unavailable"),
		}
	}
	plan, err := s.mergePlan(ctx, sessionID, tasks)
	if err != nil {
		return nil, &coordinationrecords.OverlayDataUnavailableError{
			OverlayID: sessionID,
			Stage:     "merge_plan",
			Cause:     err,
		}
	}
	return plan, nil
}

// OverlayPaths projects each authorized pending overlay strictly from its
// durable result, job, round, and published checkpoint manifest so every row
// carries the overlay owner's actual per-path root, change kind, and stale
// state. For a scoped worker, authorized overlay handles are projected from
// positive task and round bindings before calling Result so a denied peer
// never leaks or affects completeness, while an unavailable own Result, round,
// or manifest returns a typed OverlayDataUnavailableError.
func (s appOverlaySource) OverlayPaths(ctx context.Context, sessionID string) ([]coordinationrecords.OverlayPathEntry, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || s.tasks == nil || s.records == nil {
		return nil, nil
	}
	if s.isWorker && s.workerID == "" {
		return nil, nil
	}
	scopeToSelf := s.isWorker && sessionID != strings.TrimSpace(s.childSessionID)
	var (
		tasks []api.WorkerTask
		err   error
	)
	if scopeToSelf {
		tasks, err = s.tasks.ListByWorker(ctx, s.projectID, sessionID, s.workerID)
	} else {
		tasks, err = s.tasks.ListBySession(ctx, s.projectID, sessionID)
	}
	if err != nil {
		return nil, err
	}
	if len(tasks) == 0 {
		return nil, nil
	}
	plan, err := s.resolveOverlayMergePlan(ctx, sessionID, scopeToSelf, tasks)
	if err != nil || plan == nil || len(plan.Entries) == 0 {
		return nil, err
	}
	actor := workerrecords.Actor{
		SessionID:   sessionID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: sessionID,
	}

	var authorizedHandles map[string]bool
	if scopeToSelf {
		workerActor := actor
		if s.childSessionID != "" {
			workerActor = workerrecords.Actor{
				SessionID:   s.childSessionID,
				Role:        workerrecords.RoleWorker,
				PrincipalID: s.childSessionID,
			}
		}
		rounds, err := s.records.Rounds(ctx, workerActor, s.workerID)
		if err != nil {
			return nil, &coordinationrecords.OverlayDataUnavailableError{
				OverlayID: s.workerID,
				Stage:     "round",
				Cause:     err,
			}
		}
		ownedJobs := make(map[string]bool, len(rounds))
		authorizedHandles = make(map[string]bool, len(rounds))
		for _, r := range rounds {
			if jid := strings.TrimSpace(r.JobID); jid != "" {
				ownedJobs[jid] = true
			}
			if rid := strings.TrimSpace(r.ResultID); rid != "" {
				authorizedHandles[rid] = true
			}
		}
		for _, task := range tasks {
			if strings.TrimSpace(task.WorkerRecordID) != s.workerID && !ownedJobs[strings.TrimSpace(task.ID)] {
				continue
			}
			if h := strings.TrimSpace(task.ResultHandle); h != "" {
				authorizedHandles[h] = true
			}
			if ov := strings.TrimSpace(task.OverlayID); ov != "" {
				authorizedHandles[ov] = true
			}
		}
	}

	var out []coordinationrecords.OverlayPathEntry
	for _, entry := range plan.Entries {
		overlayID := strings.TrimSpace(entry.OverlayID)
		if overlayID == "" {
			continue
		}
		// Prove worker ownership from positive task/round bindings before calling
		// Result so denied peers neither leak nor affect completeness.
		if scopeToSelf && !authorizedHandles[overlayID] {
			continue
		}
		resRef, err := s.records.Result(ctx, actor, overlayID)
		if err != nil || strings.TrimSpace(resRef.WorkerID) == "" || strings.TrimSpace(resRef.JobID) == "" || (scopeToSelf && resRef.WorkerID != s.workerID) {
			return nil, &coordinationrecords.OverlayDataUnavailableError{
				OverlayID: overlayID,
				Stage:     "result",
				Cause:     err,
			}
		}
		round, ok, err := s.records.RoundByJob(ctx, resRef.JobID)
		if err != nil || !ok || strings.TrimSpace(round.WorkerID) == "" || round.WorkerID != resRef.WorkerID {
			return nil, &coordinationrecords.OverlayDataUnavailableError{
				OverlayID: overlayID,
				Stage:     "round",
				Cause:     err,
			}
		}
		checkpointID := strings.TrimSpace(round.CheckpointID)
		if checkpointID == "" || s.checkpoints == nil {
			return nil, &coordinationrecords.OverlayDataUnavailableError{
				OverlayID: overlayID,
				Stage:     "checkpoint",
			}
		}
		manifest, err := s.checkpoints.LoadManifest(checkpointID)
		if err != nil {
			return nil, &coordinationrecords.OverlayDataUnavailableError{
				OverlayID: overlayID,
				Stage:     "manifest",
				Cause:     err,
			}
		}
		for _, me := range manifest.Entries {
			rootID := strings.TrimSpace(me.Path.RootID)
			relPath := strings.TrimSpace(me.Path.Rel)
			if rootID == "" || relPath == "" {
				continue
			}
			out = append(out, coordinationrecords.OverlayPathEntry{
				OverlayID:  overlayID,
				WorkerID:   round.WorkerID,
				RootID:     rootID,
				Path:       relPath,
				ChangeKind: manifestEntryChangeKind(me),
				Complete:   !entry.PreviewStale,
			})
		}
	}
	return out, nil
}

func manifestEntryChangeKind(me checkpoint.ManifestEntry) string {
	switch {
	case me.Deleted:
		return "deleted"
	case me.Base.Kind == layeredfs.EntryAbsent:
		return "added"
	default:
		return "modified"
	}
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
