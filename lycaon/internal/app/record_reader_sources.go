package app

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

type appWorkerRosterSource struct {
	projectID    string
	rootSession  string
	namedWorkers func(ctx context.Context, sessionID string) ([]api.BoardWorker, error)
	tasks        *worker.TaskReads
	records      *workerrecords.Store
	touches      *workerworkspace.TouchLedger
	reservations func(ctx context.Context, sessionID string) ([]api.BoardReservationEntry, error)
}

func (r recordReaders) newWorkerRosterSource(projectID, rootSession string) coordinationrecords.WorkerRosterSource {
	var named func(context.Context, string) ([]api.BoardWorker, error)
	if r.boards != nil && r.boards.Snapshot != nil {
		named = r.boards.Snapshot.NamedWorkers
	}
	var tasks *worker.TaskReads
	var records *workerrecords.Store
	if r.workers != nil {
		tasks = r.workers.Tasks
		records = r.workers.Records
	}
	var reservations func(context.Context, string) ([]api.BoardReservationEntry, error)
	var touches *workerworkspace.TouchLedger
	if r.sessions != nil && r.sessions.Manager != nil && r.sessions.Manager.Workers != nil && r.sessions.Manager.Workers.Workspaces != nil {
		reservations = r.sessions.Manager.Workers.Workspaces.Reservations
		touches = r.sessions.Manager.Workers.Workspaces.Touches
	}
	if named == nil && tasks == nil && records == nil && reservations == nil && touches == nil {
		return nil
	}
	return appWorkerRosterSource{
		projectID:    projectID,
		rootSession:  strings.TrimSpace(rootSession),
		namedWorkers: named,
		tasks:        tasks,
		records:      records,
		touches:      touches,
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

func (s appWorkerRosterSource) JobStop(ctx context.Context, jobID string) (*workerrecords.JobStop, error) {
	if s.records == nil || strings.TrimSpace(jobID) == "" {
		return nil, nil
	}
	return s.records.JobStop(ctx, jobID)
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
	return s.records.RoundHistory(ctx, actor, workerID)
}

func (s appWorkerRosterSource) WorkerTouchedPaths(_ context.Context, jobID string) ([]layeredfs.QualifiedPath, bool, error) {
	if s.touches == nil || strings.TrimSpace(jobID) == "" {
		return nil, false, nil
	}
	paths, complete := s.touches.Lookup(jobID)
	return paths, complete, nil
}

func (s appWorkerRosterSource) MessageStates(ctx context.Context, workerID string) (map[int64]workerrecords.MessageState, error) {
	if s.records == nil || strings.TrimSpace(workerID) == "" || s.rootSession == "" {
		return nil, nil
	}
	actor := workerrecords.Actor{SessionID: s.rootSession, Role: workerrecords.RoleCoordinator, PrincipalID: s.rootSession}
	return s.records.Messages.MessageStates(ctx, actor, workerID)
}

func (s appWorkerRosterSource) Reservations(ctx context.Context, sessionID string) ([]api.BoardReservationEntry, error) {
	if s.reservations == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	return s.reservations(ctx, sessionID)
}

type appOverlaySource struct {
	projectID      string
	isWorker       bool
	workerID       string
	childSessionID string
	mergePlan      func(ctx context.Context, sessionID string, tasks []api.WorkerTask) (overlayplan.Plan, error)
	tasks          *worker.TaskReads
	records        *workerrecords.Store
	paths          func(context.Context, *api.WorkerTask, workerrecords.Round) ([]workspacebaseline.Change, error)
}

func (r recordReaders) newOverlaySource(tctx tools.ToolContext, top recordrelations.Topology) coordinationrecords.OverlaySource {
	if r.boards == nil || r.boards.Snapshot == nil {
		return nil
	}
	if r.workers == nil || r.workers.Tasks == nil || r.workers.Records == nil {
		return nil
	}
	return appOverlaySource{
		projectID:      tctx.Identity.ProjectID,
		isWorker:       top.IsWorker,
		workerID:       top.WorkerID,
		childSessionID: top.SessionID,
		mergePlan:      r.boards.Snapshot.OverlayMergePlan,
		tasks:          r.workers.Tasks,
		records:        r.workers.Records,
		paths:          session.ResultPaths,
	}
}

// OverlayPaths checks ownership before opening a result. A gap can name
// only a handle this reader was allowed to see.
func (s appOverlaySource) OverlayPaths(ctx context.Context, sessionID, filterOverlay, filterWorker string) ([]coordinationrecords.OverlayPathEntry, []recordrelations.Incomplete, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil, nil
	}
	if s.tasks == nil || s.records == nil {
		return nil, nil, &coordinationrecords.OverlayDataUnavailableError{
			OverlayID: sessionID,
			Stage:     "merge_plan",
			Cause:     errors.New("overlay task or record source unavailable"),
		}
	}
	if s.isWorker && s.workerID == "" {
		return nil, nil, nil
	}
	tasks, err := s.tasks.ListBySession(ctx, s.projectID, sessionID)
	if err != nil {
		return nil, nil, err
	}
	if s.mergePlan == nil {
		return nil, nil, &coordinationrecords.OverlayDataUnavailableError{
			OverlayID: sessionID,
			Stage:     "merge_plan",
			Cause:     errors.New("session merge plan source unavailable"),
		}
	}
	plan, err := s.mergePlan(ctx, sessionID, tasks)
	if err != nil {
		return nil, nil, &coordinationrecords.OverlayDataUnavailableError{
			OverlayID: sessionID,
			Stage:     "merge_plan",
			Cause:     err,
		}
	}
	if len(plan.Entries) == 0 && len(plan.UnreadableWorkers) == 0 {
		return nil, nil, nil
	}
	actor := workerrecords.Actor{
		SessionID:   sessionID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: sessionID,
	}

	var authorizedHandles map[string]bool
	var peerOwners map[string]string
	if s.isWorker {
		if authorizedHandles, peerOwners, err = s.workerResults(ctx, actor, tasks); err != nil {
			return nil, nil, err
		}
	}

	byJob := make(map[string]*api.WorkerTask, len(tasks))
	for i := range tasks {
		byJob[tasks[i].ID] = &tasks[i]
	}
	var out []coordinationrecords.OverlayPathEntry
	var gaps []recordrelations.Incomplete
	top := recordrelations.Topology{IsWorker: s.isWorker, WorkerID: s.workerID}
	named := slices.ContainsFunc(plan.Entries, func(entry api.OverlayMergePlanEntry) bool { return entry.OverlayID == filterOverlay })
	for _, name := range plan.UnreadableWorkers {
		if filterOverlay != "" && named {
			break
		}
		w, err := s.records.Resolve(ctx, actor, name)
		if err != nil {
			return nil, nil, err
		}
		if filterWorker != "" && w.ID != filterWorker {
			continue
		}
		if !top.CanSeeCoordinationRow(recordrelations.OverlayPaths, w.ID, "") {
			// An id that no readable record places may be this peer's.
			peer := coordinationrecords.OverlayPathEntry{WorkerID: w.ID}
			if placed, ok := peerOwners[filterOverlay]; !authorizedHandles[filterOverlay] && (!ok || placed == w.ID) {
				peer.OverlayID = filterOverlay
			}
			out = append(out, peer)
			continue
		}
		gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadable, Subject: name, Count: 1})
	}
	for _, entry := range plan.Entries {
		id := entry.OverlayID
		if id == "" || (filterOverlay != "" && id != filterOverlay) {
			continue
		}
		// Prove worker ownership from positive task/round bindings before calling
		// Result so denied peers never load manifests and only affect completeness
		// when queried by exact id.
		if s.isWorker && !authorizedHandles[id] {
			out = append(out, coordinationrecords.OverlayPathEntry{
				OverlayID: id,
				WorkerID:  peerOwners[id],
			})
			continue
		}
		ref, err := s.records.Result(ctx, actor, id)
		if err == nil && filterWorker != "" && ref.WorkerID != filterWorker {
			continue
		}
		if err == nil && !top.CanSeeCoordinationRow(recordrelations.OverlayPaths, ref.WorkerID, "") {
			out = append(out, coordinationrecords.OverlayPathEntry{OverlayID: id, WorkerID: ref.WorkerID})
			continue
		}
		var changes []workspacebaseline.Change
		if err == nil {
			changes, err = s.resultPaths(ctx, byJob[ref.JobID], ref)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadable, Subject: id, Count: 1})
			continue
		}
		for _, change := range changes {
			kind := string(change.Kind)
			if change.Kind == workspacebaseline.ChangeCreated {
				kind = "added"
			}
			out = append(out, coordinationrecords.OverlayPathEntry{
				OverlayID: id, WorkerID: ref.WorkerID, RootID: change.RootID,
				Path: change.ScopeRel, ChangeKind: kind, Complete: true,
			})
		}
	}
	return out, gaps, nil
}

// workerResults separates the results this worker may open from its peers',
// which it returns with their workers.
func (s appOverlaySource) workerResults(ctx context.Context, actor workerrecords.Actor, tasks []api.WorkerTask) (map[string]bool, map[string]string, error) {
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
		return nil, nil, &coordinationrecords.OverlayDataUnavailableError{
			OverlayID: s.workerID,
			Stage:     "round",
			Cause:     err,
		}
	}
	ownedJobs := make(map[string]bool, len(rounds))
	peerOwners := map[string]string{}
	authorizedHandles := make(map[string]bool, len(rounds))
	for _, r := range rounds {
		if jid := strings.TrimSpace(r.JobID); jid != "" {
			ownedJobs[jid] = true
		}
		if rid := strings.TrimSpace(r.ResultID); rid != "" {
			authorizedHandles[rid] = true
		}
	}
	for _, task := range tasks {
		wid := strings.TrimSpace(task.WorkerRecordID)
		if wid != s.workerID && !ownedJobs[strings.TrimSpace(task.ID)] {
			if wid != "" {
				if h := strings.TrimSpace(task.ResultHandle); h != "" {
					peerOwners[h] = wid
				}
				if ov := strings.TrimSpace(task.OverlayID); ov != "" {
					peerOwners[ov] = wid
				}
			}
			continue
		}
		if h := strings.TrimSpace(task.ResultHandle); h != "" {
			authorizedHandles[h] = true
		}
		if ov := strings.TrimSpace(task.OverlayID); ov != "" {
			authorizedHandles[ov] = true
		}
	}
	return authorizedHandles, peerOwners, nil
}

func (s appOverlaySource) resultPaths(ctx context.Context, task *api.WorkerTask, ref workerrecords.ResultRef) ([]workspacebaseline.Change, error) {
	round, ok, err := s.records.RoundByJob(ctx, ref.JobID)
	if err != nil {
		return nil, err
	}
	if !ok || task == nil || round.WorkerID != ref.WorkerID || round.ResultID != ref.ResultID {
		return nil, errors.New("overlay does not match its worker round")
	}
	changes, err := s.paths(ctx, task, round)
	if err != nil {
		return nil, err
	}
	for _, change := range changes {
		if change.RootID == "" || change.ScopeRel == "" {
			return nil, errors.New("overlay change has no root or path")
		}
	}
	return changes, nil
}

type appReviewSource struct {
	assignments *workflowreview.Assignments
	roots       []projectroot.RootRef
	// readable is the reader's path filter for one root.
	readable func(projectroot.RootRef) sourcerelations.Readable
	// scanFolder is the canonical folder a scan read, or "" for a scan that is gone.
	scanFolder func(ctx context.Context, scanID string) (string, error)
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

func (s appReviewSource) activeRun(ctx context.Context, sessionID string) (*api.WorkflowRun, error) {
	if s.assignments == nil || s.assignments.Runs == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	return s.assignments.Runs.ActiveBySession(ctx, sessionID)
}

func (s appReviewSource) activeBindings(ctx context.Context, sessionID string) ([]reviewcoverage.Binding, error) {
	if s.assignments == nil || s.assignments.Records == nil {
		return nil, nil
	}
	run, err := s.activeRun(ctx, sessionID)
	if err != nil || run == nil {
		return nil, err
	}
	return s.listAllBindings(ctx, run.ID, run.CurrentPhase)
}

func (s appReviewSource) Runs(ctx context.Context, sessionID string) ([]coordinationrecords.ReviewRunRecord, error) {
	run, err := s.activeRun(ctx, sessionID)
	if err != nil || run == nil {
		return nil, err
	}
	summary, err := s.assignments.Summary(ctx, run)
	if err != nil || summary == nil {
		return nil, err
	}
	return []coordinationrecords.ReviewRunRecord{{
		RunID:              summary.RunID,
		Phase:              summary.Phase,
		Revision:           summary.Revision,
		WorkIDs:            summary.WorkIDs,
		Questions:          summary.Questions,
		ReviewPrerequisite: summary.ReviewPrerequisite,
	}}, nil
}

func (s appReviewSource) Assignments(ctx context.Context, sessionID string) ([]coordinationrecords.ReviewAssignmentRecord, error) {
	bindings, err := s.activeBindings(ctx, sessionID)
	if err != nil || len(bindings) == 0 {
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
	run, err := s.activeRun(ctx, sessionID)
	if err != nil || run == nil || s.assignments.Records == nil {
		return nil, err
	}
	bindings, err := s.listAllBindings(ctx, run.ID, run.CurrentPhase)
	if err != nil || len(bindings) == 0 {
		return nil, err
	}
	places := &reviewPathPlaces{source: s, taskRoots: map[string]string{}, scanRoots: map[string]string{}, filters: map[string]func(string) bool{}}
	if s.assignments.WorkerTasks != nil {
		tasks, err := s.assignments.WorkerTasks(ctx, run.ID)
		if err != nil {
			return nil, err
		}
		for _, task := range tasks {
			if rid := strings.TrimSpace(task.WorkspaceRootID); rid != "" {
				places.taskRoots[task.ID] = rid
			}
		}
	}
	out := make([]coordinationrecords.ReviewSubjectRecord, 0, len(bindings))
	for _, binding := range bindings {
		subject, err := projectReviewBindingSubject(ctx, binding, places)
		if err != nil {
			return nil, err
		}
		out = append(out, subject)
	}
	return out, nil
}

// reviewPathPlaces answers where the paths of a review's facts are, from the
// tasks and scans that the facts name.
type reviewPathPlaces struct {
	source    appReviewSource
	taskRoots map[string]string
	scanRoots map[string]string
	filters   map[string]func(string) bool
}

// scanRoot names the folder a scan read. A scan that is gone, or that read a
// folder outside roots, answers with a name no root has: its paths stay hidden.
func (p *reviewPathPlaces) scanRoot(ctx context.Context, scanID string) (string, error) {
	if root, ok := p.scanRoots[scanID]; ok {
		return root, nil
	}
	root := "scan " + scanID
	if p.source.scanFolder != nil {
		folder, err := p.source.scanFolder(ctx, scanID)
		if err != nil {
			return "", err
		}
		i := slices.IndexFunc(p.source.roots, func(ref projectroot.RootRef) bool {
			return folder != "" && !ref.Outside && ref.ID != "" && scanRootPath(ref.Path) == folder
		})
		if i >= 0 {
			root = p.source.roots[i].ID
		}
	}
	p.scanRoots[scanID] = root
	return root, nil
}

// readable asks the reader's profile for a file, as scan_coverage does.
func (p *reviewPathPlaces) readable(ctx context.Context, rootID, rel string) (bool, error) {
	filter, ok := p.filters[rootID]
	if !ok {
		root, known := projectroot.RootRefByID(p.source.roots, rootID)
		if !known || p.source.readable == nil {
			return false, nil
		}
		var err error
		if filter, err = p.source.readable(root)(ctx); err != nil {
			return false, err
		}
		p.filters[rootID] = filter
	}
	return filter(rel), nil
}

// place binds one path of a fact and says what the reader's reach depends on.
func (p *reviewPathPlaces) place(ctx context.Context, fact reviewcoverage.Fact, raw string) (coordinationrecords.ReviewPath, error) {
	folders := make([]string, 0, len(fact.Tasks)+len(fact.Scans))
	for _, id := range fact.Tasks {
		folders = append(folders, p.taskRoots[id])
	}
	var scanned []string
	for _, id := range fact.Scans {
		root, err := p.scanRoot(ctx, id)
		if err != nil {
			return coordinationrecords.ReviewPath{}, err
		}
		scanned = append(scanned, root)
	}
	folders = append(folders, scanned...)
	rootID, rel := resolveReviewPathRoot(fact, raw, folders, p.source.roots)
	if rel == "" {
		return coordinationrecords.ReviewPath{Path: raw, Withheld: true}, nil
	}
	out := coordinationrecords.ReviewPath{RootID: rootID, Path: rel, Folders: slices.DeleteFunc(folders, func(id string) bool { return id == "" })}
	if rootID != "" && len(scanned) > 0 {
		scanned = []string{rootID}
	}
	for _, id := range scanned {
		readable, err := p.readable(ctx, id, rel)
		if err != nil {
			return coordinationrecords.ReviewPath{}, err
		}
		out.Withheld = out.Withheld || !readable
	}
	return out, nil
}

func projectReviewBindingSubject(ctx context.Context, binding reviewcoverage.Binding, places *reviewPathPlaces) (coordinationrecords.ReviewSubjectRecord, error) {
	factPathsByID := map[string][]coordinationrecords.ReviewPath{}
	factRootless := map[string]bool{}
	var facts []coordinationrecords.ReviewSubjectFact
	for _, f := range slices.Concat(binding.Subject.Facts.Obligations, binding.Subject.Facts.Gaps) {
		if len(f.Paths) == 0 {
			factRootless[f.ID] = true
			facts = append(facts, coordinationrecords.ReviewSubjectFact{ID: f.ID, Kind: f.Kind, Detail: f.Subject})
			continue
		}
		for _, raw := range f.Paths {
			place, err := places.place(ctx, f, raw)
			if err != nil {
				return coordinationrecords.ReviewSubjectRecord{}, err
			}
			factPathsByID[f.ID] = append(factPathsByID[f.ID], place)
			// Path-bearing facts omit opaque Subject text so partial redaction
			// across roots cannot leak excluded-root prose.
			facts = append(facts, coordinationrecords.ReviewSubjectFact{ID: f.ID, Kind: f.Kind, ReviewPath: place})
		}
	}

	cand := coordinationrecords.ReviewSubjectCandidate{
		Revision: binding.Subject.Candidate.Revision,
	}
	for _, a := range binding.Subject.Candidate.Assessments {
		if paths := factPathsByID[a.ID]; len(paths) > 0 {
			for _, place := range paths {
				cand.Items = append(cand.Items, coordinationrecords.ReviewCandidateItem{ID: a.ID, Disposition: a.Disposition, ReviewPath: place})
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
	}, nil
}

// resolveReviewPathRoot binds a review fact path to its root. Only workers write
// labels, so a path that a scan names has none. A bare path belongs to the one
// root all of folders name, or to none.
func resolveReviewPathRoot(fact reviewcoverage.Fact, raw string, folders []string, roots []projectroot.RootRef) (rootID, rel string) {
	bind := projectroot.BindRecordedPath
	if len(fact.Scans) > 0 {
		bind = projectroot.BindUnlabeledPath
	}
	rootID, rel, bare := bind(roots, raw)
	if !bare {
		return rootID, rel
	}
	folders = slices.Compact(slices.Sorted(slices.Values(folders)))
	if len(folders) != 1 {
		return "", rel
	}
	if _, ok := projectroot.RootRefByID(roots, folders[0]); !ok {
		return "", rel
	}
	return folders[0], rel
}

type appWorkflowRunSource struct {
	store interface {
		ActiveBySession(context.Context, string) (*api.WorkflowRun, error)
		Get(context.Context, string) (*api.WorkflowRun, error)
		ListBySession(ctx context.Context, sessionID string, limit int, statusFilter []api.WorkflowRunStatus) ([]api.WorkflowRun, error)
		GetScaffoldVars(context.Context, string) (map[string]any, error)
	}
	verdicts interface {
		ReadVerdictReceipts(context.Context, string) ([]runstate.VerdictReceipt, error)
	}
	resolver *workflowcatalog.Resolver
}

func (s appWorkflowRunSource) Latest(ctx context.Context, sessionID string) (*api.WorkflowRun, error) {
	if active, err := s.store.ActiveBySession(ctx, sessionID); err != nil || active != nil {
		return active, err
	}
	runs, err := s.store.ListBySession(ctx, sessionID, 1, nil)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	return &runs[0], nil
}

func (s appWorkflowRunSource) Plans(ctx context.Context, runID string) ([]runstate.FanoutPlan, error) {
	vars, err := s.store.GetScaffoldVars(ctx, runID)
	if err != nil {
		return nil, err
	}
	return runstate.FanoutPlans(vars), nil
}

func (s appWorkflowRunSource) Verdicts(ctx context.Context, runID string) ([]runstate.VerdictReceipt, error) {
	return s.verdicts.ReadVerdictReceipts(ctx, runID)
}

func (s appWorkflowRunSource) Refused(ctx context.Context, run *api.WorkflowRun) (*runstate.ReviewRepair, error) {
	vars, err := s.store.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	return runstate.CurrentReviewRepair(vars, run.CurrentPhase)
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
		nextPhase, _ := manifest.ResolveAdvanceTargetForRun(run, def.ID)
		out = append(out, coordinationrecords.WorkflowPhaseRecord{
			RunID:                 run.ID,
			PhaseID:               def.ID,
			Ordinal:               int64(idx + 1),
			IsCurrent:             def.ID == run.CurrentPhase,
			Terminal:              def.Terminal,
			NextPhase:             nextPhase,
			HumanApproval:         def.HumanApproval != nil,
			AdvancesAutomatically: workflowdef.EffectiveAdvancePolicy(manifest, def) == api.AdvanceWhenGateMetAuto,
		})
	}
	return out
}
