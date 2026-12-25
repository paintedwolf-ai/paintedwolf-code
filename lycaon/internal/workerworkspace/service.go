// Package workerworkspace resolves a session family's private worker working
// lanes into typed descriptors and leased workspace roots.
//
// Membership is always validated against the session family and project:
// shared-scope jobs and review-subject jobs are never members, and a
// caller-supplied job ID, worker name, or shared project never establishes
// membership.
package workerworkspace

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workeridentity"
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

// SessionReader loads session metadata for membership validation.
type SessionReader interface {
	Get(ctx context.Context, id string) (*wire.Session, error)
}

// FamilyStore abstracts the session-family SQL queries used by Service.
// When nil in Dependencies, Service wraps Dependencies.Database with db.New.
type FamilyStore interface {
	GetRootSessionID(ctx context.Context, id string) (string, error)
	ListSessionTreeIDs(ctx context.Context, rootSessionID string) ([]string, error)
	ListWorkerJobsInSessionFamily(ctx context.Context, arg db.ListWorkerJobsInSessionFamilyParams) ([]db.ListWorkerJobsInSessionFamilyRow, error)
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

// Dependencies supplies the stores and services used by Service.
type Dependencies struct {
	Database       db.Handle
	FamilyStore    FamilyStore
	Sessions       SessionReader
	Workers        worker.WorkerQueue
	Branches       worker.WorkerBranches
	Projects       project.Registry
	Incarnations   *branchgen.Registry
	ChangeProducer ChangeProducer
	Background     BackgroundRunner
}

// Service lists and resolves worker workspaces for a session family.
type Service struct {
	queries        FamilyStore
	sessions       SessionReader
	workers        worker.WorkerQueue
	branches       worker.WorkerBranches
	projects       project.Registry
	incarnations   *branchgen.Registry
	changeProducer ChangeProducer
	background     BackgroundRunner

	lifeCtx    context.Context
	lifeCancel context.CancelFunc
	flights    sync.WaitGroup

	familyLookups  atomic.Int64
	familyJobsRead atomic.Int64

	restoreMu       sync.Mutex
	closed          bool
	restores        map[string]*restoreFlight
	restoreJoinHook func()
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
		producer = workspace.ComputeWorkerTreeChanges
	}
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	return &Service{
		queries:        q,
		sessions:       deps.Sessions,
		workers:        deps.Workers,
		branches:       deps.Branches,
		projects:       deps.Projects,
		incarnations:   inc,
		changeProducer: producer,
		background:     deps.Background,
		lifeCtx:        lifeCtx,
		lifeCancel:     lifeCancel,
		restores:       make(map[string]*restoreFlight),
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
	// unread is set when the worker could not be read; the descriptor then holds its key alone.
	unread error
}

// Descriptors returns the session family's worker workspaces grouped by
// worker record. It uses database facts and at most one volume stat per
// distinct volume, taking no lease and performing no rebuild.
func (s *Service) Descriptors(ctx context.Context, person people.Person, projectID, sessionID string) ([]Descriptor, error) {
	bindings, err := s.familyBindings(ctx, person, projectID, sessionID)
	if err != nil {
		return nil, unavailable(err)
	}
	out := make([]Descriptor, 0, len(bindings))
	for _, b := range bindings {
		if b.unread != nil {
			return nil, unavailable(b.unread)
		}
		out = append(out, b.descriptor)
	}
	return out, nil
}

func isNotFoundErr(err error) bool {
	return errors.Is(err, store.ErrSessionNotFound) || errors.Is(err, sql.ErrNoRows)
}

func (s *Service) familyBindings(ctx context.Context, person people.Person, projectID, sessionID string) ([]laneBinding, error) {
	projectID = strings.TrimSpace(projectID)
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || s.sessions == nil || s.workers == nil || projectID == "" || sessionID == "" {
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

	lanes, err := s.familyLanes(ctx, projectID, sessionID, rootID)
	if err != nil {
		return nil, err
	}
	volCache := make(map[string]bool)
	volumePresent := func(branchRoot string) bool {
		volKey := enginepaths.WorkerPlacementFolderOf(branchRoot)
		if volKey == "" {
			return true
		}
		if ok, cached := volCache[volKey]; cached {
			return ok
		}
		ok := workspace.BranchVolumeAvailable(branchRoot) == nil
		volCache[volKey] = ok
		return ok
	}

	bindings := make([]laneBinding, 0, len(lanes))
	for _, lane := range lanes {
		if lane.unread == nil {
			bindings = append(bindings, s.buildLaneBinding(ctx, projectID, lane, volumePresent))
			continue
		}
		bindings = append(bindings, lane.unreadBinding(projectID))
	}
	return bindings, ctx.Err()
}

// workerLane is the work of one worker in a session family.
type workerLane struct {
	workerRecordID string
	jobID          string
	tasks          []wire.WorkerTask
	// unread is set when one of the worker's jobs could not be read.
	unread error
}

func (l *workerLane) unreadBinding(projectID string) laneBinding {
	return laneBinding{descriptor: Descriptor{WorkspaceKey: workeridentity.WorkspaceKey(projectID, l.workerRecordID, l.jobID)}, unread: l.unread}
}

// familyLanes groups the family's jobs by worker, ordered by worker.
func (s *Service) familyLanes(ctx context.Context, projectID, sessionID, rootID string) ([]*workerLane, error) {
	familyIDs := map[string]bool{rootID: true, sessionID: true}
	byKey := make(map[string]*workerLane)
	lane := func(recordID, jobID string) *workerLane {
		key := cmp.Or(recordID, jobID)
		l, ok := byKey[key]
		if !ok {
			l = &workerLane{workerRecordID: recordID, jobID: jobID}
			byKey[key] = l
		}
		return l
	}
	read := 0
	add := func(task *wire.WorkerTask) {
		read++
		if strings.TrimSpace(task.ProjectID) != projectID || !familyIDs[strings.TrimSpace(task.ParentSessionID)] || !isPrivateWorkingLane(task) {
			return
		}
		l := lane(strings.TrimSpace(task.WorkerRecordID), strings.TrimSpace(task.ID))
		l.tasks = append(l.tasks, *task)
	}
	if s.queries != nil {
		ids, err := s.queries.ListSessionTreeIDs(ctx, rootID)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			familyIDs[id] = true
		}
		jobs, err := s.queries.ListWorkerJobsInSessionFamily(ctx, db.ListWorkerJobsInSessionFamilyParams{RootSessionID: rootID, ProjectID: projectID})
		if err != nil {
			return nil, err
		}
		for _, job := range jobs {
			task, ok, err := s.workers.ReadTask(ctx, job.ID)
			switch {
			case err != nil:
				lane(job.WorkerRecordID, job.ID).unread = fmt.Errorf("read worker %s: %w", job.ID, err)
			case ok:
				add(task)
			}
		}
	} else {
		listed, err := s.workers.List(ctx, projectID)
		if err != nil {
			return nil, err
		}
		for i := range listed {
			add(&listed[i])
		}
	}
	s.familyLookups.Add(1)
	s.familyJobsRead.Add(int64(read))
	lanes := make([]*workerLane, 0, len(byKey))
	for _, key := range slices.Sorted(maps.Keys(byKey)) {
		lanes = append(lanes, byKey[key])
	}
	return lanes, nil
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

// isPrivateWorkingLane reports whether task belongs to a write-scoped private
// working lane. Reviewers and shared-scope jobs are excluded.
func isPrivateWorkingLane(task *wire.WorkerTask) bool {
	if task == nil {
		return false
	}
	if !task.EffectiveScope().IsWrite() {
		return false
	}
	if strings.TrimSpace(task.ReviewOf) != "" {
		return false
	}
	return true
}

func (s *Service) buildLaneBinding(ctx context.Context, projectID string, lane *workerLane, volumePresent func(branchRoot string) bool) laneBinding {
	workerRecordID, tasks := lane.workerRecordID, lane.tasks
	// Order tasks oldest to newest by round / CreatedAt / ID so tasks[len-1] is latest.
	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].Round != tasks[j].Round {
			return tasks[i].Round < tasks[j].Round
		}
		if !tasks[i].CreatedAt.Equal(tasks[j].CreatedAt) {
			return tasks[i].CreatedAt.Before(tasks[j].CreatedAt)
		}
		return tasks[i].ID < tasks[j].ID
	})
	latest := tasks[len(tasks)-1]
	bindingTask := latest
	branchRoot := strings.TrimSpace(latest.WorkspaceRoot)
	var laneGen int64

	if workerRecordID != "" && s.queries != nil {
		prep, err := s.queries.GetLatestWorkerWorkspacePreparation(ctx, workerRecordID)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				lane.unread = err
				return lane.unreadBinding(projectID)
			}
		} else if strings.TrimSpace(prep.PreparationRef) != "" {
			prepRoot := strings.TrimSpace(prep.PreparationRef)
			branchRoot = prepRoot
			laneGen = prep.BindingGeneration
			cleanPrep := filepath.Clean(prepRoot)
			matched := false
			for i := len(tasks) - 1; i >= 0; i-- {
				if strings.TrimSpace(tasks[i].WorkspaceRoot) != "" && filepath.Clean(tasks[i].WorkspaceRoot) == cleanPrep {
					bindingTask = tasks[i]
					matched = true
					break
				}
			}
			if !matched {
				bindingTask = latest
				bindingTask.WorkspaceRoot = prepRoot
			}
		}
	}

	taskCopy := bindingTask
	state, incarnation := s.classifyLaneState(&latest, &taskCopy, branchRoot, laneGen, volumePresent)
	roots := s.descriptorRoots(ctx, &taskCopy, branchRoot)

	desc := Descriptor{
		WorkspaceKey:   workeridentity.WorkspaceKey(projectID, workerRecordID, latest.ID),
		WorkerRecordID: workerRecordID,
		BindingJobID:   taskCopy.ID,
		WorkerName:     strings.TrimSpace(latest.WorkerName),
		AgentType:      strings.TrimSpace(latest.AgentType),
		Brief:          strings.TrimSpace(latest.Brief),
		State:          state,
		Incarnation:    incarnation,
		Roots:          roots,
		BranchRoot:     branchRoot,
		ChildSessionID: strings.TrimSpace(latest.ChildSessionID),
		LaneGeneration: laneGen,
	}
	return laneBinding{descriptor: desc, bindingTask: &taskCopy}
}

func (s *Service) classifyLaneState(
	latest, bindingTask *wire.WorkerTask,
	branchRoot string,
	laneGen int64,
	volumePresent func(branchRoot string) bool,
) (State, string) {
	if branchRoot != "" {
		if snap, _, ok := workspace.BranchWorkspaceState(branchRoot); ok && snap.Readiness == claim.StateRecoveryRequired {
			return StateRecovering, ""
		}
	}
	if latest != nil && (latest.WorkspacePreparation != nil ||
		(branchRoot == "" && latest.Status.IsExecuting())) {
		return StatePreparing, ""
	}
	if branchRoot != "" && !volumePresent(branchRoot) {
		return StateVolumeUnavailable, ""
	}
	if branchRoot != "" {
		present, err := workspace.BranchTreePresent(branchRoot)
		if err != nil {
			return StateRecovering, ""
		}
		if present {
			return StateReady, s.incarnations.TokenForLane(branchRoot, laneGen)
		}
	}
	if worker.BranchRecoverable(bindingTask) {
		return StateCleared, ""
	}
	return StateGone, ""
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
