package bgprocess

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

const DefaultMaxBackground = 4

const DefaultMaxRecent = 16

// DefaultMaxAwaited bounds intentional overlap in the awaited command lane.
const DefaultMaxAwaited = 4

var (
	ErrBackgroundCapReached = errors.New("background process cap reached")
	ErrAwaitedCapReached    = errors.New("awaited command concurrency cap reached")
	ErrProcessNotFound      = errors.New("background process not found")
	ErrProcessNotRunning    = errors.New("background process is not running")
)

// StreamPublisher emits incremental background process output over SSE.
type StreamPublisher func(ctx context.Context, projectID, sessionID string, ev api.BackgroundProcessEvent)

// Config tunes per-session background process limits.
type Config struct {
	MaxBackground        int
	MaxAwaited           int
	MaxRecent            int
	RingBufferBytes      int
	ListenerObserver     ListenerObserver
	SweepInterval        time.Duration
	OutputCoalesceWindow time.Duration
	// Mono is the monotonic clock that dates program writes.
	Mono func() time.Duration
}

func DefaultConfig() Config {
	return Config{
		MaxBackground:        DefaultMaxBackground,
		MaxAwaited:           DefaultMaxAwaited,
		MaxRecent:            DefaultMaxRecent,
		RingBufferBytes:      DefaultRingBufferBytes,
		SweepInterval:        DefaultSweepInterval,
		OutputCoalesceWindow: DefaultOutputCoalesceWindow,
	}
}

// Registry composes session-scoped process services and launches pipelines.
type Registry struct {
	jobs            *processTable
	sweeper         *listenerSweeper
	ringBufferBytes int
	Terminal        *Terminal
	Output          *Output
	Lifecycle       *ProcessLifecycle
}

// processTable serializes admission, process state, and teardown across services.
type processTable struct {
	mu               sync.Mutex
	drains           map[string]*sessionDrain
	sessions         map[string]map[string]*Process
	projectProcs     map[string]map[string]*Process
	projectRevisions map[string]int64
	workDirs         map[string]string
	ports            map[string][]string
	pids             map[string][]int
	detachingRoots   map[string][]string
	deletingProjects map[string]bool
	deletingSessions map[string]bool
	sequences        map[string]*outputSequence
	closed           bool
	maxBackground    int
	maxAwaited       int
	maxRecent        int
	onHandleEvicted  func(sessionID, handle string)
}

// Terminal owns held PTY interaction and sealed captures.
type Terminal struct {
	jobs            *processTable
	sweeper         *listenerSweeper
	ringBufferBytes int
	Output          *Output
	Lifecycle       *ProcessLifecycle
}

// Output owns capture screening, projections, and observer publication.
type Output struct {
	jobs            *processTable
	sweeper         *listenerSweeper
	ringBufferBytes int
	runs            processruns.Recorder
	publish         StreamPublisher
	publishProject  ProjectBackgroundPublisher
	complete        CompletionPublisher
	refused         RefusalPublisher
	projector       *captureprojection.Projector
	screenMemory    func() (*toolcontract.ProgramMemory, error)
	watchOutput     func(ctx context.Context, sessionID, handle string)
	mono            func() time.Duration
	// epoch identifies this store. Its sequences and offsets end with it.
	epoch string
	// unrecorded holds, by session and handle, the ends the database refused.
	unrecorded map[string]map[string]processruns.End
}

// ProcessLifecycle owns settlement, termination, and resource release.
type ProcessLifecycle struct {
	jobs    *processTable
	sweeper *listenerSweeper
	output  *Output
}

var ErrRegistryClosed = errors.New("background registry closed")

// NewRegistry constructs an empty background process registry.
func NewRegistry(cfg Config, hooks Hooks) *Registry {
	if cfg.MaxBackground <= 0 {
		cfg.MaxBackground = DefaultMaxBackground
	}
	if cfg.MaxAwaited <= 0 {
		cfg.MaxAwaited = DefaultMaxAwaited
	}
	if cfg.RingBufferBytes <= 0 {
		cfg.RingBufferBytes = DefaultRingBufferBytes
	}
	if cfg.MaxRecent <= 0 {
		cfg.MaxRecent = DefaultMaxRecent
	}
	if cfg.Mono == nil {
		cfg.Mono = monotonic
	}
	if hooks.Runs == nil {
		hooks.Runs = processruns.Discard
	}
	screenMemory := sync.OnceValues(func() (*toolcontract.ProgramMemory, error) {
		limits, err := toolcontract.CatalogProgramMemoryLimits()
		if err != nil {
			return nil, err
		}
		return toolcontract.NewProgramMemory(limits)
	})
	jobs := &processTable{
		sessions:         make(map[string]map[string]*Process),
		projectProcs:     make(map[string]map[string]*Process),
		projectRevisions: make(map[string]int64),
		workDirs:         make(map[string]string),
		ports:            make(map[string][]string),
		pids:             make(map[string][]int),
		detachingRoots:   make(map[string][]string),
		deletingProjects: make(map[string]bool),
		deletingSessions: make(map[string]bool),
		sequences:        make(map[string]*outputSequence),
		maxBackground:    cfg.MaxBackground,
		maxAwaited:       cfg.MaxAwaited,
		maxRecent:        cfg.MaxRecent,
	}
	sweeper := newListenerSweeper(jobs, cfg, hooks.PublishProject)
	output := &Output{
		screenMemory:    screenMemory,
		jobs:            jobs,
		sweeper:         sweeper,
		ringBufferBytes: cfg.RingBufferBytes,
		runs:            hooks.Runs,
		unrecorded:      map[string]map[string]processruns.End{},
		publish:         hooks.Publish,
		publishProject:  hooks.PublishProject,
		complete:        hooks.Complete,
		refused:         hooks.Refused,
		mono:            cfg.Mono,
		epoch:           uuid.NewString(),
	}
	lifecycle := &ProcessLifecycle{jobs: jobs, sweeper: sweeper, output: output}
	terminal := &Terminal{jobs: jobs, sweeper: sweeper, ringBufferBytes: cfg.RingBufferBytes, Output: output, Lifecycle: lifecycle}
	return &Registry{
		jobs:            jobs,
		sweeper:         sweeper,
		ringBufferBytes: cfg.RingBufferBytes,
		Terminal:        terminal,
		Output:          output,
		Lifecycle:       lifecycle,
	}
}

// SetCaptureProjector installs the process-output projection.
func (r *Output) SetCaptureProjector(projector *captureprojection.Projector) {
	if r == nil {
		return
	}
	r.jobs.mu.Lock()
	r.projector = projector
	r.jobs.mu.Unlock()
}

func (r *processTable) lookup(sessionID, handle string) (*Process, error) {
	if r == nil {
		return nil, fmt.Errorf("background registry not configured")
	}
	sessionID = strings.TrimSpace(sessionID)
	handle = strings.TrimSpace(handle)
	r.mu.Lock()
	defer r.mu.Unlock()
	procs := r.sessions[sessionID]
	if procs == nil {
		return nil, ErrProcessNotFound
	}
	proc, ok := procs[handle]
	if !ok {
		return nil, ErrProcessNotFound
	}
	return proc, nil
}

func (r *processTable) remove(sessionID, handle string) {
	var owned completionResources
	r.mu.Lock()
	defer func() {
		r.mu.Unlock()
		owned.release()
	}()
	procs := r.sessions[sessionID]
	if procs == nil {
		return
	}
	if proc := procs[handle]; proc != nil {
		proc.discarded = true
		owned = proc.resources.take()
		r.unindexProjectProcessLocked(proc)
	}
	delete(procs, handle)
	delete(r.workDirs, handle)
	delete(r.ports, handle)
	delete(r.pids, handle)
	if len(procs) == 0 {
		delete(r.sessions, sessionID)
	}
}

func (r *processTable) countRunningBackgroundLocked(sessionID string) int {
	n := 0
	for _, proc := range r.ownedProcessesLocked(sessionID) {
		if proc.mode == JobModeBackground && (proc.running || proc.pendingDrainLocked()) {
			n++
		}
	}
	return n
}

func (r *processTable) runningConflictsLocked(sessionID, runKey string) (duplicates, awaited []string) {
	for _, proc := range r.ownedProcessesLocked(sessionID) {
		if !proc.running || proc.kind != processKindPipeline {
			continue
		}
		if proc.runKey == runKey {
			duplicates = append(duplicates, proc.Handle)
		}
		if proc.mode == JobModeAwaited {
			awaited = append(awaited, proc.Handle)
		}
	}
	sort.Strings(duplicates)
	sort.Strings(awaited)
	return duplicates, awaited
}

func (r *processTable) pruneCompletedLocked(sessionID string) {
	procs := r.sessions[sessionID]
	if len(procs) == 0 {
		return
	}
	type completedJob struct {
		handle     string
		projectID  string
		finishedAt time.Time
	}
	var completed []completedJob
	for handle, proc := range procs {
		if !proc.running && proc.hasExit {
			completed = append(completed, completedJob{
				handle:     handle,
				projectID:  proc.ProjectID,
				finishedAt: proc.finishedAt,
			})
		}
	}
	if len(completed) <= r.maxRecent {
		return
	}
	sort.Slice(completed, func(i, j int) bool {
		return completed[i].finishedAt.Before(completed[j].finishedAt)
	})
	for _, job := range completed[:len(completed)-r.maxRecent] {
		delete(procs, job.handle)
		r.cleanupHandleAuxLocked(sessionID, job.projectID, job.handle)
		if fn := r.onHandleEvicted; fn != nil {
			go fn(sessionID, job.handle)
		}
	}
}

// ProcessesUnderRoot returns live background jobs in projectID or sessionIDs
// whose canonical working directory is within rootPath.
func (r *Registry) ProcessesUnderRoot(projectID string, sessionIDs map[string]struct{}, rootPath string) []RootProcess {
	if r == nil || r.jobs == nil {
		return nil
	}
	projectID = strings.TrimSpace(projectID)
	rootPath = strings.TrimSpace(rootPath)
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	var out []RootProcess
	for sessionID, procs := range r.jobs.sessions {
		for handle, proc := range procs {
			if proc == nil || !proc.running || proc.silent {
				continue
			}
			if !matchesProjectOrSessions(proc, sessionID, projectID, sessionIDs) {
				continue
			}
			workDir := r.jobs.workDirs[handle]
			if rootPath != "" && !projectroot.PathWithinRoot(rootPath, workDir) {
				continue
			}
			out = append(out, RootProcess{
				Handle:    handle,
				SessionID: sessionID,
				Cwd:       workDir,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SessionID == out[j].SessionID {
			return out[i].Handle < out[j].Handle
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out
}

func matchesProjectOrSessions(proc *Process, sessionID, projectID string, sessionIDs map[string]struct{}) bool {
	if projectID != "" && proc.ProjectID == projectID {
		return true
	}
	if len(sessionIDs) > 0 {
		_, ok := sessionIDs[sessionID]
		return ok
	}
	return projectID == ""
}

func (r *processTable) countRunningAwaitedLocked(sessionID string) int {
	n := 0
	for _, proc := range r.ownedProcessesLocked(sessionID) {
		if proc.mode == JobModeAwaited && (proc.running || proc.pendingDrainLocked()) {
			n++
		}
	}
	return n
}
