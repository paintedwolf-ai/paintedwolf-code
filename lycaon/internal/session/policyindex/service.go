package policyindex

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

type Store interface {
	Get(context.Context, string) (*api.Session, error)
}

type Roots interface {
	Applies(context.Context, string, *api.Session) (bool, error)
	Roots(context.Context, *api.Session) ([]projectroot.RootRef, error)
}

type policyIndexBuild struct {
	sessionID     string
	workspacePath string
	seq           uint64
	callID        string
	role          string
	cancel        context.CancelFunc
	done          chan struct{}
	state         *governance.AgentsMDSessionState
	err           error
}

type Service struct {
	store          Store
	roots          Roots
	renderer       prompts.PromptTemplateEngine
	cache          scopedstore.LRU[*governance.AgentsMDSessionState]
	buildMu        sync.Mutex
	buildSeq       atomic.Uint64
	inflight       map[string]*policyIndexBuild
	lifeCtx        context.Context
	lifeCancel     context.CancelFunc
	closed         bool
	bgWG           sync.WaitGroup
	listIndex      func(context.Context, string) ([]governance.ResolvedAgentsMD, error)
	delivered      scopedstore.LRU[deliveredGroup]
	observed       scopedstore.LRU[*scopeMemory]
	workspaceRoots func(context.Context, *api.Session) ([]projectroot.RootRef, error)
}

// New returns a policy service whose workspace index is built by listIndex,
// normally governance.ListIndex.
func New(store Store, roots Roots, listIndex func(context.Context, string) ([]governance.ResolvedAgentsMD, error)) *Service {
	return &Service{store: store, roots: roots, listIndex: listIndex}
}

func (s *Service) SetRenderer(renderer prompts.PromptTemplateEngine) {
	s.renderer = renderer
}

// Stop closes admission and cancels all in-flight background index builds.
func (s *Service) Stop() {
	if s == nil {
		return
	}
	s.buildMu.Lock()
	s.closed = true
	if s.lifeCancel != nil {
		s.lifeCancel()
	}
	for id, b := range s.inflight {
		if b.cancel != nil {
			b.cancel()
		}
		delete(s.inflight, id)
	}
	s.buildMu.Unlock()
}

// Wait drains all admitted background index builds until completion or ctx cancellation.
func (s *Service) Wait(ctx context.Context) error {
	if s == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) Forget(sessionID string) {
	if s == nil {
		return
	}
	s.buildMu.Lock()
	if b := s.inflight[sessionID]; b != nil {
		if b.cancel != nil {
			b.cancel()
		}
		delete(s.inflight, sessionID)
	}
	s.cache.Delete(sessionID)
	s.buildMu.Unlock()
	s.observed.Delete(sessionID)
}

var (
	agentsMDInjectMaxBodyOnce sync.Once
	agentsMDInjectMaxBody     int
)

func (m *Service) lifecycleCtxLocked() context.Context {
	if m.lifeCtx == nil {
		m.lifeCtx, m.lifeCancel = context.WithCancel(context.Background())
		if m.closed {
			m.lifeCancel()
		}
	}
	return m.lifeCtx
}

func (m *Service) startOrJoinBuild(ctx context.Context, sessionID, workspacePath string) (*policyIndexBuild, bool) {
	caller := observability.CallIdentityFromContext(ctx)
	rootHash := observability.OpaqueRootHash(workspacePath)
	m.buildMu.Lock()
	if m.closed {
		m.buildMu.Unlock()
		return finishedBuild(sessionID, workspacePath, &governance.AgentsMDSessionState{RootPath: workspacePath}, context.Canceled), false
	}
	if m.inflight == nil {
		m.inflight = map[string]*policyIndexBuild{}
	}
	if existing := m.inflight[sessionID]; existing != nil {
		if existing.workspacePath == workspacePath {
			m.buildMu.Unlock()
			return existing, true
		}
		// Supersede older root generation build at its cancelable boundary.
		if existing.cancel != nil {
			existing.cancel()
		}
		delete(m.inflight, sessionID)
	}
	// A build that published after the caller's unlocked check is joined.
	if state, ok := m.publishedState(sessionID, workspacePath); ok {
		m.buildMu.Unlock()
		return finishedBuild(sessionID, workspacePath, state, nil), true
	}
	buildBase := observability.WithoutPrepProgressMonitor(context.WithoutCancel(ctx))
	buildCtx, cancel := context.WithCancel(buildBase)
	stopLife := context.AfterFunc(m.lifecycleCtxLocked(), cancel) //nolint:contextcheck // detached background build cancels on manager lifecycle close
	b := &policyIndexBuild{
		sessionID:     sessionID,
		workspacePath: workspacePath,
		seq:           m.buildSeq.Add(1),
		callID:        caller.CallID,
		role:          string(caller.Role),
		cancel:        cancel,
		done:          make(chan struct{}),
	}
	m.inflight[sessionID] = b
	// Register worker inside buildMu so Close cannot observe zero workers before Add.
	m.bgWG.Add(1)
	m.buildMu.Unlock()

	go func() {
		defer m.bgWG.Done()
		defer stopLife()
		defer cancel()
		spanCtx, buildSpan := observability.BeginBlockingPhase(buildCtx, observability.PhasePolicyIndexBuild, observability.PhaseOwner{}, nil,
			"wait_mode", "owner",
			"root_hash", rootHash,
			"job_seq", b.seq,
		)
		var (
			index    []governance.ResolvedAgentsMD
			buildErr error
		)
		if workspacePath != "" {
			index, buildErr = m.listIndex(spanCtx, workspacePath)
		}
		m.buildMu.Lock()
		superseded := m.closed || m.inflight[sessionID] != b || buildCtx.Err() != nil
		if superseded {
			if buildErr == nil {
				buildErr = context.Canceled
			}
			b.state = &governance.AgentsMDSessionState{RootPath: workspacePath}
			b.err = buildErr
		} else {
			state, _ := m.cache.Load(sessionID)
			if state == nil || state.RootPath != workspacePath {
				state = &governance.AgentsMDSessionState{RootPath: workspacePath}
			}
			if buildErr == nil && workspacePath != "" {
				state.SetIndex(index)
			}
			m.cache.Store(sessionID, state)
			delete(m.inflight, sessionID)
			b.state = state
			b.err = buildErr
		}
		m.buildMu.Unlock()
		buildSpan.End(buildErr)
		close(b.done)
	}()
	return b, false
}

func finishedBuild(sessionID, workspacePath string, state *governance.AgentsMDSessionState, err error) *policyIndexBuild {
	done := make(chan struct{})
	close(done)
	return &policyIndexBuild{sessionID: sessionID, workspacePath: workspacePath, done: done, state: state, err: err}
}

func (m *Service) scheduleWarm(ctx context.Context, sessionID, workspacePath string) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	workspacePath = strings.TrimSpace(workspacePath)
	if workspacePath == "" {
		return
	}
	if _, ok := m.publishedState(sessionID, workspacePath); ok {
		return
	}
	_, _ = m.startOrJoinBuild(ctx, sessionID, workspacePath)
}

func (m *Service) publishedState(sessionID, workspacePath string) (*governance.AgentsMDSessionState, bool) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return nil, false
	}
	workspacePath = strings.TrimSpace(workspacePath)
	state, ok := m.cache.Load(sessionID)
	if !ok || state == nil || state.RootPath != workspacePath || !state.Indexed() {
		return nil, false
	}
	return state, true
}

func (m *Service) ensureState(ctx context.Context, sessionID, workspacePath string) *governance.AgentsMDSessionState {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return &governance.AgentsMDSessionState{}
	}
	workspacePath = strings.TrimSpace(workspacePath)
	if state, ok := m.publishedState(sessionID, workspacePath); ok {
		return state
	}
	if workspacePath == "" {
		return &governance.AgentsMDSessionState{}
	}
	rootHash := observability.OpaqueRootHash(workspacePath)
	b, joining := m.startOrJoinBuild(ctx, sessionID, workspacePath)
	waitMode := "owner"
	if joining {
		waitMode = "waiter"
	}
	_, waitSpan := observability.BeginBlockingPhase(ctx, observability.PhasePolicyIndexWait,
		observability.PhaseOwner{JobSeq: b.seq, CallID: b.callID, Role: observability.CallRole(b.role)}, nil,
		"wait_mode", waitMode,
		"root_hash", rootHash,
	)
	select {
	case <-b.done:
		waitSpan.End(b.err)
		if b.state == nil {
			return &governance.AgentsMDSessionState{RootPath: workspacePath}
		}
		return b.state
	case <-ctx.Done():
		waitSpan.End(ctx.Err())
		return &governance.AgentsMDSessionState{RootPath: workspacePath}
	}
}

// Warm caches AGENTS.md index metadata for a session workspace.
func (m *Service) Warm(ctx context.Context, sess *api.Session) {
	if m == nil || sess == nil {
		return
	}
	if applies, err := m.roots.Applies(ctx, projectcontrib.SurfaceAgentsMD, sess); err != nil || !applies {
		return
	}
	workspacePath, err := m.sessionPath(ctx, sess)
	if err != nil {
		return
	}
	m.ensureState(ctx, sess.ID, workspacePath)
}

// IndexSnapshot is the published AGENTS.md index of a session's active root.
// The zero value is the answer while no index is published.
type IndexSnapshot struct {
	// Message renders the index; it is empty when nothing is listed.
	Message api.Message
	// RootOnly reports that the published index lists no policy below the
	// active root. Until an index is published nested policy is assumed, so
	// overlay guidance is not promoted into the stable prefix.
	RootOnly bool
}

// Index returns the published index without blocking on or joining a
// recursive directory survey. When none is published and warm is set, it
// schedules a background build; read-only projections pass warm false.
func (m *Service) Index(ctx context.Context, sess *api.Session, warm bool) IndexSnapshot {
	if m == nil || sess == nil || m.roots == nil {
		return IndexSnapshot{}
	}
	if applies, err := m.roots.Applies(ctx, projectcontrib.SurfaceAgentsMD, sess); err != nil || !applies {
		return IndexSnapshot{}
	}
	workspacePath, err := m.sessionPath(ctx, sess)
	if err != nil {
		return IndexSnapshot{}
	}
	state, ok := m.publishedState(sess.ID, workspacePath)
	if !ok {
		if warm {
			m.scheduleWarm(ctx, sess.ID, workspacePath)
		}
		return IndexSnapshot{}
	}
	index := state.Snapshot()
	snapshot := IndexSnapshot{RootOnly: rootOnly(index)}
	if len(index) == 0 || m.renderer == nil {
		return snapshot
	}
	renderer := prompts.NewInjectRenderer(m.renderer)
	block, err := governance.BuildIndexInject(ctx, renderer, sess.ID, index)
	if err != nil || strings.TrimSpace(block.Content) == "" {
		return snapshot
	}
	snapshot.Message = m.message(ctx, sess, block)
	return snapshot
}

func rootOnly(index []governance.ResolvedAgentsMD) bool {
	overlayRel := settingsoverlay.Rel("AGENTS.md")
	for _, entry := range index {
		if entry.Path != "AGENTS.md" && entry.Path != overlayRel {
			return false
		}
	}
	return true
}

func (m *Service) maxBodyBytes() int {
	agentsMDInjectMaxBodyOnce.Do(func() {
		agentsMDInjectMaxBody = governance.DefaultAgentsMDInjectMaxBodyBytes
		root := ""
		if m != nil {
			if fe, ok := m.renderer.(*prompts.FileTemplateEngine); ok && fe != nil {
				root = strings.TrimSpace(fe.Layers().ModuleRoot)
			}
		}
		if root == "" {
			root = configlayout.FindModuleRoot()
		}
		if root == "" {
			return
		}
		budgets, err := prompts.LoadPromptBudgets()
		if err != nil || budgets == nil || budgets.AgentsMDInject == nil || budgets.AgentsMDInject.MaxBodyBytes <= 0 {
			return
		}
		agentsMDInjectMaxBody = budgets.AgentsMDInject.MaxBodyBytes
	})
	if agentsMDInjectMaxBody <= 0 {
		return governance.DefaultAgentsMDInjectMaxBodyBytes
	}
	return agentsMDInjectMaxBody
}

func (m *Service) Chain(ctx context.Context, sess *api.Session, relPath string) (api.Message, error) {
	if m == nil || m.renderer == nil || sess == nil {
		return api.Message{}, nil
	}
	if applies, err := m.roots.Applies(ctx, projectcontrib.SurfaceAgentsMD, sess); err != nil || !applies {
		return api.Message{}, err
	}
	relPath = strings.TrimSpace(relPath)
	if relPath == "" {
		return api.Message{}, nil
	}
	return m.forPaths(ctx, sess, []string{relPath})
}

// ForPaths renders the policy chain for suggested task paths.
func (m *Service) ForPaths(ctx context.Context, sessionID, workspacePath string, paths []string) (api.Message, error) {
	sess := &api.Session{ID: sessionID, WorkspacePath: workspacePath}
	if m.store != nil {
		if loaded, err := m.store.Get(ctx, sessionID); err == nil && loaded != nil {
			sess = loaded
		}
	}
	if applies, err := m.roots.Applies(ctx, projectcontrib.SurfaceAgentsMD, sess); err != nil || !applies {
		return api.Message{}, err
	}
	return m.forPaths(ctx, sess, paths)
}

func (m *Service) message(ctx context.Context, sess *api.Session, block governance.AgentsMDInject) api.Message {
	msg := api.Message{RequestAssembly: requestframe.State{Role: requestframe.ProjectGuidance}, Role: api.MessageRoleSystem, Content: block.Content, Origin: api.MessageOriginProject, Authority: api.ContentAuthorityDeveloper, TrustTier: api.ContentTrustTierTrusted}
	roots, rootsErr := m.sessionRoots(ctx, sess)
	if rootsErr != nil {
		return msg
	}
	root, err := projectroot.ActiveRoot(roots, sess.WorkspaceRootID)
	if err != nil {
		return msg
	}
	capture := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: sess.ProjectID},
		Source: tools.InvocationSource{Roots: roots,
			ActiveRootID: root.ID},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	for _, path := range block.Paths {
		capture.RecordSourcePath(path, api.NavigationEntryKindFile)
	}
	msg.SourceContext = sourceref.Mentioned(capture.Effects.Out.SourceContext, msg.Content)
	return msg
}
