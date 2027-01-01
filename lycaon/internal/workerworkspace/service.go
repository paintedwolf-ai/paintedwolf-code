// Package workerworkspace resolves a session family's private worker working
// lanes into typed descriptors and leased workspace roots.
//
// Membership is always validated against the session family and project:
// shared-scope jobs and review-subject jobs are never members, and a
// caller-supplied job ID, worker name, or shared project never establishes
// membership.
package workerworkspace

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// State is the lifecycle state of a worker's own copy of the project.
type State string

const (
	StatePreparing         State = "preparing"
	StateRecovering        State = "recovering"
	StateVolumeUnavailable State = "volume_unavailable"
	StateReady             State = "ready"
	StateCleared           State = "cleared"
	StateGone              State = "gone"
	// StateNone is a worker that has no copy of the project.
	StateNone State = "none"
)

// Root describes one captured root in a worker workspace descriptor.
type Root struct {
	CapturedRootID string
	Label          string
	IsPrimary      bool
	DisplayPrefix  string
}

// Descriptor summarizes one worker's own copy of the project in a session family.
// Computing it uses database facts and volume stats only — no lease, scan,
// watch, or materialization.
type Descriptor struct {
	WorkspaceKey   string
	WorkerRecordID string
	BindingJobID   string
	Preparation    int64
	WorkerName     string
	AgentType      string
	Brief          string
	State          State
	Incarnation    string
	Roots          []Root
	BranchRoot     string
	ChildSessionID string
	LaneGeneration int64
}

// Label names the workspace for people: the worker's name, else its agent
// type, else a short form of its key.
func (d Descriptor) Label() string {
	return workeridentity.DisplayLabel(d.WorkerName, d.AgentType, d.WorkspaceKey)
}

// WithoutCopy describes the same worker with no copy of the project.
func (d Descriptor) WithoutCopy() Descriptor {
	return Descriptor{
		WorkspaceKey: d.WorkspaceKey, WorkerRecordID: d.WorkerRecordID, WorkerName: d.WorkerName, AgentType: d.AgentType,
		Brief: d.Brief, State: StateNone, ChildSessionID: d.ChildSessionID,
	}
}

// SessionReader loads session metadata for membership validation.
type SessionReader interface {
	Get(ctx context.Context, id string) (*wire.Session, error)
}

// FamilyStore abstracts the session-family SQL queries used by Service.
// When nil in Dependencies, Service wraps Dependencies.Database with db.New.
type FamilyStore interface {
	GetRootSessionID(ctx context.Context, id string) (string, error)
	ListSessionTreeIDs(ctx context.Context, rootSessionID string) ([]string, error)
	ListWorkerJobIDsInSessionFamily(ctx context.Context, arg db.ListWorkerJobIDsInSessionFamilyParams) ([]string, error)
	GetLatestWorkerWorkspacePreparation(ctx context.Context, workerID string) (db.WorkerWorkspacePreparations, error)
}

// Stats records read-path work counters for V2 verification.
type Stats struct {
	FamilyLookups  int64
	FamilyJobsRead int64
}

// BackgroundRunner runs tracked detached work on the host's lifetime context
// so engine shutdown can cancel and await in-flight restores.
type BackgroundRunner interface {
	Go(parent context.Context, fn func(ctx context.Context))
}

// Branches leases either a job binding or a preparation that has no job.
type Branches interface {
	worker.WorkerBranches
	LeasePreparedBranch(ctx context.Context, workerID string, generation int64) (*worker.BranchLease, error)
	RestorePreparedBranch(ctx context.Context, workerID string, generation int64) (*worker.BranchLease, bool, error)
}

// Dependencies supplies the stores and services used by Service.
type Dependencies struct {
	DataDir        string
	Database       db.Handle
	FamilyStore    FamilyStore
	Sessions       SessionReader
	Tasks          worker.WorkerTasks
	Branches       Branches
	Projects       project.Registry
	Incarnations   *branchgen.Registry
	ChangeProducer ChangeProducer
	Background     BackgroundRunner
}

// Service lists and resolves worker workspaces for a session family.
type Service struct {
	dataDir        string
	queries        FamilyStore
	sessions       SessionReader
	tasks          worker.WorkerTasks
	branches       Branches
	projects       project.Registry
	incarnations   *branchgen.Registry
	changeProducer ChangeProducer
	background     BackgroundRunner
	damaged        db.DamagedRows

	lifeCtx    context.Context
	lifeCancel context.CancelFunc
	flights    sync.WaitGroup

	familyLookups  atomic.Int64
	familyJobsRead atomic.Int64

	restoreMu       sync.Mutex
	closed          bool
	restores        map[restoreKey]*restoreFlight
	restoreJoinHook func()
}

// A workspace key survives a new preparation, even one with no job.
type restoreKey struct {
	workspace   string
	job         string
	preparation int64
}

type restoreFlight struct {
	done   chan struct{}
	result RestoreResult
	err    error
}

// RestoreResult reports the outcome of an explicit Restore intent.
type RestoreResult struct {
	Descriptor       Descriptor
	Restored         bool
	Incarnation      string
	UnavailableFiles []string
	SubstitutedFiles []string
	Materialize      workspacebaseline.MaterializeReport
}

// New constructs a worker workspace service.
func New(deps Dependencies) *Service {
	q := deps.FamilyStore
	if q == nil && deps.Database != nil {
		q = db.New(deps.Database)
	}
	inc := deps.Incarnations
	if inc == nil {
		inc = branchgen.New()
	}
	producer := deps.ChangeProducer
	if producer == nil {
		stateRoot := deps.DataDir
		producer = func(ctx context.Context, root string, roots []projectroot.RootRef) (workspace.WorkerTreeChangeSet, error) {
			return workspace.ComputeWorkerTreeChanges(ctx, stateRoot, root, roots)
		}
	}
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	return &Service{
		dataDir:        deps.DataDir,
		queries:        q,
		sessions:       deps.Sessions,
		tasks:          deps.Tasks,
		branches:       deps.Branches,
		projects:       deps.Projects,
		incarnations:   inc,
		changeProducer: producer,
		background:     deps.Background,
		lifeCtx:        lifeCtx,
		lifeCancel:     lifeCancel,
		restores:       make(map[restoreKey]*restoreFlight),
	}
}

// Close cancels the service's lifetime context and waits for all in-flight
// restore goroutines to exit. Safe to call more than once.
func (s *Service) Close() {
	if s == nil {
		return
	}
	s.restoreMu.Lock()
	s.closed = true
	if s.lifeCancel != nil {
		s.lifeCancel()
	}
	s.restoreMu.Unlock()
	s.flights.Wait()
}

// Stats returns cumulative family lookup and job-read counters (V2).
func (s *Service) Stats() Stats {
	if s == nil {
		return Stats{}
	}
	return Stats{
		FamilyLookups:  s.familyLookups.Load(),
		FamilyJobsRead: s.familyJobsRead.Load(),
	}
}

type laneBinding struct {
	descriptor  Descriptor
	bindingTask *wire.WorkerTask
	members     []wire.WorkerTask
}

// Descriptors returns the session family's worker workspaces grouped by
// worker record, inspecting the folders without leasing or rebuilding them.
func (s *Service) Descriptors(ctx context.Context, person people.Person, projectID, sessionID string) ([]Descriptor, error) {
	bindings, err := s.familyBindings(ctx, person, projectID, sessionID)
	if err != nil {
		return nil, &Fault{Kind: FaultUnavailable, Message: "worker workspace unavailable", Cause: err}
	}
	out := make([]Descriptor, 0, len(bindings))
	for _, b := range bindings {
		out = append(out, b.descriptor)
	}
	return out, nil
}

// Workers returns every worker of the session family, including those that work
// without a copy of the project, which have StateNone.
func (s *Service) Workers(ctx context.Context, person people.Person, projectID, sessionID string) ([]Descriptor, error) {
	groups, err := s.familyWorkers(ctx, person, projectID, sessionID)
	if err != nil {
		return nil, &Fault{Kind: FaultUnavailable, Message: "worker workspace unavailable", Cause: err}
	}
	out := make([]Descriptor, 0, len(groups))
	for _, g := range groups {
		if len(g.lanes) == 0 {
			out = append(out, g.withoutCopy(strings.TrimSpace(projectID)))
			continue
		}
		b, err := s.buildLaneBinding(ctx, strings.TrimSpace(projectID), g.workerRecordID, g.lanes)
		if err != nil {
			return nil, &Fault{Kind: FaultUnavailable, Message: "worker workspace unavailable", Cause: err}
		}
		out = append(out, b.descriptor)
	}
	return out, nil
}

// familyWorker is one worker's jobs. Its lanes are the jobs that wrote in the
// worker's own copy of the project.
type familyWorker struct {
	workerRecordID string
	tasks, lanes   []wire.WorkerTask
}

func (w *familyWorker) withoutCopy(projectID string) Descriptor {
	sortRounds(w.tasks)
	latest := w.tasks[len(w.tasks)-1]
	return Descriptor{
		WorkspaceKey: workeridentity.WorkspaceKey(projectID, w.workerRecordID, latest.ID), WorkerRecordID: w.workerRecordID,
		WorkerName: strings.TrimSpace(latest.WorkerName), AgentType: strings.TrimSpace(latest.AgentType), Brief: strings.TrimSpace(latest.Brief),
		ChildSessionID: strings.TrimSpace(latest.ChildSessionID),
	}.WithoutCopy()
}

func isNotFoundErr(err error) bool {
	return errors.Is(err, store.ErrSessionNotFound) || errors.Is(err, sql.ErrNoRows)
}

func (s *Service) familyBindings(ctx context.Context, person people.Person, projectID, sessionID string) ([]laneBinding, error) {
	groups, err := s.familyWorkers(ctx, person, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	bindings := make([]laneBinding, 0, len(groups))
	for _, g := range groups {
		if len(g.lanes) == 0 {
			continue
		}
		b, err := s.buildLaneBinding(ctx, strings.TrimSpace(projectID), g.workerRecordID, g.lanes)
		if err != nil {
			return nil, err
		}
		bindings = append(bindings, b)
	}
	return bindings, nil
}

func (s *Service) familyWorkers(ctx context.Context, person people.Person, projectID, sessionID string) ([]*familyWorker, error) {
	projectID = strings.TrimSpace(projectID)
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || s.sessions == nil || s.tasks == nil || projectID == "" || sessionID == "" {
		return nil, nil
	}
	sess, err := s.sessions.Get(ctx, sessionID)
	if err != nil {
		if isNotFoundErr(err) {
			return nil, nil
		}
		return nil, err
	}
	if sess == nil {
		return nil, nil
	}
	if strings.TrimSpace(sess.ProjectID) != projectID {
		return nil, nil
	}
	rootID, err := s.resolveRootSessionID(ctx, sess)
	if err != nil {
		return nil, err
	}
	rootSess := sess
	if rootID != sess.ID {
		rs, rErr := s.sessions.Get(ctx, rootID)
		if rErr != nil {
			if isNotFoundErr(rErr) {
				return nil, nil
			}
			return nil, rErr
		}
		if rs == nil {
			return nil, nil
		}
		rootSess = rs
	}
	if strings.TrimSpace(rootSess.ProjectID) != projectID {
		return nil, nil
	}
	// Fail closed on person ownership, matching chat-scoped source routes.
	ownerID := strings.TrimSpace(rootSess.OwnerPersonID)
	callerID := strings.TrimSpace(person.ID)
	if ownerID == "" || callerID == "" || ownerID != callerID {
		return nil, nil
	}

	familyIDs := map[string]bool{rootID: true, sessionID: true}
	var tasks []wire.WorkerTask
	if s.queries != nil {
		ids, treeErr := s.queries.ListSessionTreeIDs(ctx, rootID)
		if treeErr != nil {
			return nil, treeErr
		}
		for _, id := range ids {
			familyIDs[id] = true
		}
		jobIDs, jobsErr := s.queries.ListWorkerJobIDsInSessionFamily(ctx, db.ListWorkerJobIDsInSessionFamilyParams{
			RootSessionID: rootID,
			ProjectID:     projectID,
		})
		if jobsErr != nil {
			return nil, jobsErr
		}
		tasks = make([]wire.WorkerTask, 0, len(jobIDs))
		for _, jobID := range jobIDs {
			task, ok, err := s.tasks.ReadTask(ctx, jobID)
			if db.IsDamaged(err) {
				s.damaged.LeaveOut(ctx, jobID, "a worker job cannot be read and its workspace is left out until it is repaired", "job_id", jobID, "error", err)
				continue
			}
			if err != nil {
				return nil, err
			}
			s.damaged.Read(jobID)
			if ok && task != nil {
				tasks = append(tasks, *task)
			}
		}
	} else {
		listed, listErr := s.tasks.List(ctx, projectID)
		if listErr != nil {
			return nil, listErr
		}
		tasks = listed
	}
	s.familyLookups.Add(1)
	s.familyJobsRead.Add(int64(len(tasks)))

	groupsByKey := make(map[string]*familyWorker)
	var groupOrder []string

	for _, task := range tasks {
		if strings.TrimSpace(task.ProjectID) != projectID {
			continue
		}
		if !familyIDs[strings.TrimSpace(task.ParentSessionID)] {
			continue
		}
		recID := strings.TrimSpace(task.WorkerRecordID)
		gk := recID
		if gk == "" {
			gk = strings.TrimSpace(task.ID)
		}
		g, exists := groupsByKey[gk]
		if !exists {
			g = &familyWorker{workerRecordID: recID}
			groupsByKey[gk] = g
			groupOrder = append(groupOrder, gk)
		}
		g.tasks = append(g.tasks, task)
		if isPrivateWorkingLane(&task) {
			g.lanes = append(g.lanes, task)
		}
	}

	sort.Strings(groupOrder)
	groups := make([]*familyWorker, 0, len(groupOrder))
	for _, gk := range groupOrder {
		groups = append(groups, groupsByKey[gk])
	}
	return groups, nil
}

func (s *Service) resolveRootSessionID(ctx context.Context, sess *wire.Session) (string, error) {
	if sess == nil {
		return "", nil
	}
	if root := strings.TrimSpace(sess.RootSessionID); root != "" {
		return root, nil
	}
	if s.queries != nil {
		root, err := s.queries.GetRootSessionID(ctx, sess.ID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return sess.ID, nil
			}
			return "", err
		}
		if strings.TrimSpace(root) != "" {
			return strings.TrimSpace(root), nil
		}
	}
	return sess.ID, nil
}

// isPrivateWorkingLane reports whether task wrote in its worker's own copy of
// the project. Reviewers, project-reading jobs, and isolated read-only jobs are
// excluded.
func isPrivateWorkingLane(task *wire.WorkerTask) bool {
	if workerrecords.WorkspaceKindOf(task) != wire.WorkerWorkspaceKindOwnFolder {
		return false
	}
	return task.EffectiveScope().IsWrite()
}

// sortRounds orders a worker's jobs oldest first.
func sortRounds(tasks []wire.WorkerTask) {
	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].Round != tasks[j].Round {
			return tasks[i].Round < tasks[j].Round
		}
		if !tasks[i].CreatedAt.Equal(tasks[j].CreatedAt) {
			return tasks[i].CreatedAt.Before(tasks[j].CreatedAt)
		}
		return tasks[i].ID < tasks[j].ID
	})
}

func (s *Service) buildLaneBinding(
	ctx context.Context,
	projectID, workerRecordID string,
	tasks []wire.WorkerTask,
) (laneBinding, error) {
	sortRounds(tasks)
	latest := tasks[len(tasks)-1]
	bindingTask := &latest
	branchRoot := strings.TrimSpace(latest.WorkspaceRoot)
	var laneGen, preparation int64

	if workerRecordID != "" && s.queries != nil {
		prep, err := s.queries.GetLatestWorkerWorkspacePreparation(ctx, workerRecordID)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return laneBinding{}, err
			}
		} else if strings.TrimSpace(prep.PreparationRef) != "" {
			prepRoot := strings.TrimSpace(prep.PreparationRef)
			branchRoot = prepRoot
			laneGen = prep.BindingGeneration
			preparation = prep.Generation
			bindingTask = nil
		}
	}

	// A worker key survives a refresh. Only rounds bound to the selected
	// branch belong to this preparation, including its earlier rounds.
	root := filepath.Clean(branchRoot)
	members := slices.DeleteFunc(tasks, func(task wire.WorkerTask) bool {
		path := strings.TrimSpace(task.WorkspaceRoot)
		return path == "" || filepath.Clean(path) != root
	})
	if len(members) != 0 {
		bindingTask = &members[len(members)-1]
	}

	state, incarnation := StateVolumeUnavailable, ""
	var roots []Root
	if err := workspace.BranchVolumeAvailable(s.dataDir, branchRoot); err == nil {
		if bindingTask == nil && branchRoot != "" {
			state, incarnation = s.preparedState(branchRoot, laneGen)
		} else {
			state, incarnation, err = s.classifyLaneState(&latest, bindingTask, branchRoot, laneGen)
			if err != nil {
				return laneBinding{}, err
			}
		}
		roots = s.descriptorRoots(ctx, bindingTask, branchRoot)
	} else if !errors.Is(err, workspace.ErrBranchVolumeUnavailable) {
		return laneBinding{}, err
	}

	desc := Descriptor{
		WorkspaceKey:   workeridentity.WorkspaceKey(projectID, workerRecordID, latest.ID),
		WorkerRecordID: workerRecordID,
		WorkerName:     strings.TrimSpace(latest.WorkerName),
		AgentType:      strings.TrimSpace(latest.AgentType),
		Brief:          strings.TrimSpace(latest.Brief),
		State:          state,
		Incarnation:    incarnation,
		Roots:          roots,
		BranchRoot:     branchRoot,
		ChildSessionID: strings.TrimSpace(latest.ChildSessionID),
		LaneGeneration: laneGen,
		Preparation:    preparation,
	}
	if bindingTask != nil {
		desc.BindingJobID = bindingTask.ID
	}
	return laneBinding{descriptor: desc, bindingTask: bindingTask, members: members}, nil
}

func (s *Service) preparedState(root string, generation int64) (State, string) {
	origin, err := workspace.ReadBranchOrigin(root)
	if err != nil {
		return StateRecovering, ""
	}
	snap, ok := workspace.BranchWorkspaceState(root)
	if !ok || snap.Readiness == claim.StateRecoveryRequired || snap.Readiness == claim.StateFailedPreparation {
		return StateRecovering, ""
	}
	switch origin {
	case workspace.BranchPresent:
		return StateReady, s.incarnations.TokenForLane(root, generation)
	case workspace.BranchRecoverable:
		return StateCleared, ""
	case workspace.BranchLost:
		return StateGone, ""
	case workspace.BranchUnknown:
		return StateRecovering, ""
	}
	return StateRecovering, ""
}

func (s *Service) classifyLaneState(
	latest, bindingTask *wire.WorkerTask,
	branchRoot string,
	laneGen int64,
) (State, string, error) {
	if branchRoot != "" {
		if snap, ok := workspace.BranchWorkspaceState(branchRoot); ok && snap.Readiness == claim.StateRecoveryRequired {
			return StateRecovering, "", nil
		}
	}
	if latest != nil && (latest.WorkspacePreparation != nil ||
		(branchRoot == "" && latest.Status.IsExecuting())) {
		return StatePreparing, "", nil
	}
	if branchRoot != "" {
		present, err := workspace.BranchTreePresent(branchRoot)
		if err != nil {
			return "", "", err
		}
		if present {
			return StateReady, s.incarnations.TokenForLane(branchRoot, laneGen), nil
		}
	}
	if worker.BranchRecoverable(bindingTask) {
		return StateCleared, "", nil
	}
	return StateGone, "", nil
}

func (s *Service) descriptorRoots(ctx context.Context, task *wire.WorkerTask, branchRoot string) []Root {
	var refs []projectroot.RootRef
	if branchRoot != "" {
		if addr, err := workspace.BranchRootAddresses(branchRoot); err == nil && len(addr) > 0 {
			refs = addr
		}
	}
	if len(refs) == 0 && task != nil {
		refs = worker.TaskRootRefs(ctx, task, s.projects)
	}
	if len(refs) == 0 {
		return nil
	}
	activeRootID := ""
	for _, r := range refs {
		if r.IsPrimary {
			activeRootID = r.ID
			break
		}
	}
	if activeRootID == "" && len(refs) > 0 {
		activeRootID = refs[0].ID
	}
	out := make([]Root, 0, len(refs))
	for _, r := range refs {
		prefix := ""
		if r.ID != activeRootID && r.Label != "" {
			prefix = "@" + r.Label + "/"
		}
		out = append(out, Root{
			CapturedRootID: r.ID,
			Label:          r.Label,
			IsPrimary:      r.IsPrimary,
			DisplayPrefix:  prefix,
		})
	}
	return out
}

// SubscribeIncarnation subscribes to incarnation advances on the underlying
// branchgen registry.
func (s *Service) SubscribeIncarnation(fn func(branchRoot string)) func() {
	if s == nil || s.incarnations == nil {
		return func() {}
	}
	return s.incarnations.Subscribe(fn)
}

// ComputeChangeMarks computes structured divergence change marks for a leased
// worker workspace without triggering any observation or negative lookup.
func (s *Service) ComputeChangeMarks(ctx context.Context, branchRoot string, roots []projectroot.RootRef) (*ChangeMarks, error) {
	if s == nil || s.changeProducer == nil {
		return UnavailableChangeMarks(), nil
	}
	set, err := s.changeProducer(ctx, branchRoot, roots)
	if err != nil {
		return UnavailableChangeMarks(), err
	}
	return BuildChangeMarks(set), nil
}
