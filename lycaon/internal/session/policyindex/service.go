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
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type Store interface {
	Get(context.Context, string) (*api.Session, error)
}

type Roots interface {
	Applies(context.Context, string, *api.Session) bool
	Roots(context.Context, *api.Session) ([]projectroot.RootRef, error)
}

type policyIndexBuild struct {
	seq    uint64
	callID string
	role   string
	done   chan struct{}
	state  *governance.AgentsMDSessionState
	err    error
}

type Service struct {
	store          Store
	roots          Roots
	renderer       prompts.PromptTemplateEngine
	cache          scopedstore.LRU[*governance.AgentsMDSessionState]
	buildMu        sync.Mutex
	buildSeq       atomic.Uint64
	inflight       map[string]*policyIndexBuild
	onWait         func(callID, waitMode string)
	listIndex      func(string) ([]governance.ResolvedAgentsMD, error)
	delivered      scopedstore.LRU[deliveredGroup]
	observed       scopedstore.LRU[*scopeMemory]
	workspaceRoots func(context.Context, *api.Session) ([]projectroot.RootRef, error)
}

func New(store Store, roots Roots) *Service {
	return &Service{store: store, roots: roots}
}

// SetListIndex overrides the workspace policy index loader (used by tests and isolated fixtures).
func (s *Service) SetListIndex(fn func(string) ([]governance.ResolvedAgentsMD, error)) {
	if s != nil {
		s.listIndex = fn
	}
}

func (s *Service) SetRenderer(renderer prompts.PromptTemplateEngine) {
	s.renderer = renderer
}

func (s *Service) Forget(sessionID string) {
	if s != nil {
		s.cache.Delete(sessionID)
		s.observed.Delete(sessionID)
	}
}

var (
	agentsMDInjectMaxBodyOnce sync.Once
	agentsMDInjectMaxBody     int
)

func (m *Service) ensureState(ctx context.Context, sessionID, workspacePath string) *governance.AgentsMDSessionState {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return &governance.AgentsMDSessionState{}
	}
	workspacePath = strings.TrimSpace(workspacePath)
	if state, ok := m.cache.Load(sessionID); ok && state != nil && state.RootPath == workspacePath && (state.Indexed() || workspacePath == "") {
		return state
	}
	key := sessionID + "\x00" + workspacePath
	rootHash := observability.OpaqueRootHash(workspacePath)

	// Atomically create or join the single shared inflight build under buildMu so
	// owner identity and waiter registration always refer to the same job.
	m.buildMu.Lock()
	if state, ok := m.cache.Load(sessionID); ok && state != nil && state.RootPath == workspacePath && (state.Indexed() || workspacePath == "") {
		m.buildMu.Unlock()
		return state
	}
	b, joining := m.inflight[key]
	if !joining {
		caller := observability.CallIdentityFromContext(ctx)
		b = &policyIndexBuild{
			seq:    m.buildSeq.Add(1),
			callID: caller.CallID,
			role:   string(caller.Role),
			done:   make(chan struct{}),
		}
		if m.inflight == nil {
			m.inflight = map[string]*policyIndexBuild{}
		}
		m.inflight[key] = b
		m.buildMu.Unlock()

		// Shared build outlives any single caller's cancellation; retries still happen on error.
		shared := context.WithoutCancel(ctx)
		go func() {
			buildCtx, buildSpan := observability.BeginBlockingPhase(shared, "policy_index_build", nil,
				"wait_mode", "owner",
				"root_hash", rootHash,
				"job_seq", b.seq,
			)
			state, _ := m.cache.Load(sessionID)
			if state == nil || state.RootPath != workspacePath {
				state = &governance.AgentsMDSessionState{RootPath: workspacePath}
			}
			var buildErr error
			if !state.Indexed() && workspacePath != "" {
				buildErr = m.buildIndex(buildCtx, state, workspacePath)
			}
			m.cache.Store(sessionID, state)
			b.state = state
			b.err = buildErr
			m.buildMu.Lock()
			if m.inflight[key] == b {
				delete(m.inflight, key)
			}
			m.buildMu.Unlock()
			buildSpan.End(buildErr)
			close(b.done)
		}()
	} else {
		m.buildMu.Unlock()
	}

	waitMode := "owner"
	if joining {
		waitMode = "waiter"
	}
	_, waitSpan := observability.BeginBlockingPhase(ctx, "policy_index_wait", nil,
		"wait_mode", waitMode,
		"root_hash", rootHash,
		"owner_job_seq", b.seq,
		"owner_call_id", b.callID,
		"owner_role", b.role,
	)
	if m.onWait != nil {
		m.onWait(observability.CallIdentityFromContext(ctx).CallID, waitMode)
	}
	select {
	case <-b.done:
		waitSpan.End(b.err)
		return b.state
	case <-ctx.Done():
		waitSpan.End(ctx.Err())
		return &governance.AgentsMDSessionState{RootPath: workspacePath}
	}
}

func (m *Service) buildIndex(ctx context.Context, state *governance.AgentsMDSessionState, workspacePath string) error {
	workspacePath = strings.TrimSpace(workspacePath)
	if state == nil || workspacePath == "" {
		return nil
	}
	index, err := m.loadIndex(ctx, workspacePath)
	if err != nil {
		return err
	}
	state.SetIndex(index)
	return nil
}

func (m *Service) loadIndex(ctx context.Context, workspacePath string) ([]governance.ResolvedAgentsMD, error) {
	if m.listIndex != nil {
		return m.listIndex(workspacePath)
	}
	return governance.ListIndex(ctx, workspacePath)
}

// Warm caches AGENTS.md index metadata for a session workspace.
func (m *Service) Warm(ctx context.Context, sess *api.Session) {
	if m == nil || sess == nil {
		return
	}
	if !m.roots.Applies(ctx, projectcontrib.SurfaceAgentsMD, sess) {
		return
	}
	workspacePath, err := m.sessionPath(ctx, sess)
	if err != nil {
		return
	}
	m.ensureState(ctx, sess.ID, workspacePath)
}

func (m *Service) Index(ctx context.Context, sess *api.Session) (api.Message, bool) {
	if m == nil || m.renderer == nil || sess == nil {
		return api.Message{}, false
	}
	if !m.roots.Applies(ctx, projectcontrib.SurfaceAgentsMD, sess) {
		return api.Message{}, false
	}
	workspacePath, err := m.sessionPath(ctx, sess)
	if err != nil {
		return api.Message{}, false
	}
	state := m.ensureState(ctx, sess.ID, workspacePath)
	index := state.Snapshot()
	if len(index) == 0 {
		return api.Message{}, false
	}
	renderer := prompts.NewInjectRenderer(m.renderer)
	block, err := governance.BuildIndexInject(ctx, renderer, sess.ID, index)
	if err != nil || strings.TrimSpace(block.Content) == "" {
		return api.Message{}, false
	}
	return m.message(ctx, sess, block), true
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
	if !m.roots.Applies(ctx, projectcontrib.SurfaceAgentsMD, sess) {
		return api.Message{}, nil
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
	if !m.roots.Applies(ctx, projectcontrib.SurfaceAgentsMD, sess) {
		return api.Message{}, nil
	}
	return m.forPaths(ctx, sess, paths)
}

func (m *Service) message(ctx context.Context, sess *api.Session, block governance.AgentsMDInject) api.Message {
	msg := api.Message{Role: api.MessageRoleSystem, Content: block.Content, Origin: api.MessageOriginProject, Authority: api.ContentAuthorityDeveloper, TrustTier: api.ContentTrustTierTrusted}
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
