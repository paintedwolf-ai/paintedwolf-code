package policyindex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/messageview"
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
	workspacePath string
	cancel        context.CancelFunc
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
		b.cancel()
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
		b.cancel()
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

// scheduleWarm starts a background build unless the workspace's index is
// published or already being built.
func (m *Service) scheduleWarm(ctx context.Context, sessionID, workspacePath string) {
	workspacePath = strings.TrimSpace(workspacePath)
	if m == nil || strings.TrimSpace(sessionID) == "" || workspacePath == "" {
		return
	}
	rootHash := observability.OpaqueRootHash(workspacePath)
	m.buildMu.Lock()
	defer m.buildMu.Unlock()
	if m.closed {
		return
	}
	if _, ok := m.publishedState(sessionID, workspacePath); ok {
		return
	}
	if m.inflight == nil {
		m.inflight = map[string]*policyIndexBuild{}
	}
	if existing := m.inflight[sessionID]; existing != nil {
		if existing.workspacePath == workspacePath {
			return
		}
		// Supersede older root generation build at its cancelable boundary.
		existing.cancel()
		delete(m.inflight, sessionID)
	}
	buildBase := observability.WithoutPrepProgressMonitor(context.WithoutCancel(ctx))
	buildCtx, cancel := context.WithCancel(buildBase)
	stopLife := context.AfterFunc(m.lifecycleCtxLocked(), cancel) //nolint:contextcheck // detached background build cancels on manager lifecycle close
	b := &policyIndexBuild{workspacePath: workspacePath, cancel: cancel}
	jobSeq := m.buildSeq.Add(1)
	m.inflight[sessionID] = b
	// Register worker inside buildMu so Close cannot observe zero workers before Add.
	m.bgWG.Add(1)

	go func() {
		defer m.bgWG.Done()
		defer stopLife()
		defer cancel()
		spanCtx, buildSpan := observability.BeginBlockingPhase(buildCtx, observability.PhasePolicyIndexBuild, observability.PhaseOwner{}, nil,
			"wait_mode", "owner",
			"root_hash", rootHash,
			"job_seq", jobSeq,
		)
		index, buildErr := m.listIndex(spanCtx, workspacePath)
		m.buildMu.Lock()
		superseded := m.closed || m.inflight[sessionID] != b || buildCtx.Err() != nil
		if superseded {
			if buildErr == nil {
				buildErr = context.Canceled
			}
		} else {
			state, _ := m.cache.Load(sessionID)
			if state == nil || state.RootPath != workspacePath {
				state = &governance.AgentsMDSessionState{RootPath: workspacePath}
			}
			if buildErr == nil {
				state.SetIndex(index)
			}
			m.cache.Store(sessionID, state)
			delete(m.inflight, sessionID)
		}
		m.buildMu.Unlock()
		buildSpan.End(buildErr)
	}()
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
	applies, err := m.roots.Applies(ctx, projectcontrib.SurfaceAgentsMD, sess)
	if err != nil {
		return IndexSnapshot{}
	}
	if !applies {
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
	snapshot.Message.ID = messageview.ProjectGuidanceIndexID
	digest := sha256.Sum256([]byte(block.Content))
	snapshot.Message.RequestAssembly.Inputs = map[string]string{"published_index": hex.EncodeToString(digest[:])}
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

// ForPaths renders the policy chain for suggested task paths.
func (m *Service) ForPaths(ctx context.Context, sessionID, workspacePath string, paths []string) (api.Message, error) {
	sess := &api.Session{ID: sessionID, WorkspacePath: workspacePath}
	if m.store != nil {
		if loaded, err := m.store.Get(ctx, sessionID); err == nil && loaded != nil {
			sess = loaded
		}
	}
	applies, err := m.roots.Applies(ctx, projectcontrib.SurfaceAgentsMD, sess)
	if err != nil {
		return api.Message{}, err
	}
	if !applies {
		return api.Message{}, nil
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
