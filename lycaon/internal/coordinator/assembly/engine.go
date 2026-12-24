package assembly

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/pkg/api"
)

const defaultCoordinatorPromptTemplate = "agents/coordinator-core.md"

// AgentProfileResolver resolves agent profiles for prompt template selection.
type AgentProfileResolver interface {
	Get(id string) (agentdef.Profile, error)
}

// ActiveWorkflowManifest holds runtime fields from the active workflow manifest.
type ActiveWorkflowManifest struct {
	CoordinatorProfile string
	// Archive names the sealed version a retired run reads its guidance from.
	Archive string
}

// WorkflowManifestSource supplies active workflow manifest fields for assembly.
type WorkflowManifestSource interface {
	ActiveManifest(ctx context.Context, sessionID string) (ActiveWorkflowManifest, bool)
}

// ScanGuidanceHook prepends ephemeral scan guidance before LLM completion.
type ScanGuidanceHook interface {
	PrependGuidance(ctx context.Context, sessionID string, messages []api.Message) []api.Message
}

type BoardPrependHook interface {
	PrependBoardIfChanged(ctx context.Context, sess *api.Session, reader prompts.Reader, run api.CoordinatorRunContext) (block string, ok bool)
	WorkerBoard(ctx context.Context, sess *api.Session, reader prompts.Reader) (block string, ok bool)
	BoardInjectHash(sessionID string) string
	InvalidateOrientation(sessionID string)
}

// BoardOrientReadyRecorder marks recon_or_board_ready after pack-board inject.
type BoardOrientReadyRecorder interface {
	RecordBoardOrientReady(ctx context.Context, sessionID, injectKey string) error
}

// WorkspaceRootsLoader supplies prompt workspace root rows for a session.
type WorkspaceRootsLoader func(ctx context.Context, sess *api.Session) (roots []map[string]any, rootCount int, activePath string, omittedCount int)

// ProjectOverlayRootPaths resolves ordered overlay root paths for prompt/rules warm.
type ProjectOverlayRootPaths func(ctx context.Context, sess *api.Session) []string

// SessionView resolves the catalog-derived registries for a session turn.
// When wired its answer is authoritative; unwired means device (Active) loaders.
type SessionView func(ctx context.Context, sess *api.Session) *catalogview.View

// AgentsMDIndex is the session's published AGENTS.md index.
type AgentsMDIndex struct {
	// Message renders the index; it is empty when none is published.
	Message api.Message
	// RootOnly reports that the published index lists no policy below the
	// active root. It is false while no index is published.
	RootOnly bool
}

// AgentsMDIndexInjector returns the published session AGENTS.md index. warm
// asks the owner to build one in the background when none is published.
type AgentsMDIndexInjector func(ctx context.Context, sess *api.Session, warm bool) AgentsMDIndex

// AgentsMDPoliciesInjector renders current guidance for resolved working scopes.
type AgentsMDPoliciesInjector func(ctx context.Context, sess *api.Session, history []api.Message) (AgentsMDPolicyDelivery, error)

// AgentsMDRootPoliciesInjector projects active-root guidance without turn side effects.
type AgentsMDRootPoliciesInjector func(ctx context.Context, sess *api.Session) AgentsMDPolicyDelivery

// AgentsMD groups project guidance index and policy delivery hooks.
type AgentsMD struct {
	Index        AgentsMDIndexInjector
	Policies     AgentsMDPoliciesInjector
	RootPolicies AgentsMDRootPoliciesInjector
}

// SelectionSource exposes the session ledger's current prompt selection.
type SelectionSource interface {
	LoadedTools(string) map[string]bool
	FullCatalog(string) bool
}

// SkillSource answers which skill the session's turn was given.
type SkillSource interface {
	SkillPreload(sessionID string) *turnload.SkillPreload
	SkillPointer(sessionID string) *turnload.SkillRank
}

// AssemblyDeps wires prompt message assembly for coordinator and worker turns.
// Deliveries are the pages a request carries that commit only after its
// response succeeds, so a failed request shows them again.
type Deliveries struct {
	SiblingNotes SiblingNoteDeliveryRecorder
	Messages     MessageDeliveryRecorder
	Watches      WatchDeliveryRecorder
}

// WorkerRosterSource returns a coordinator session's bounded worker roster.
type WorkerRosterSource func(ctx context.Context, sessionID string) (rows []map[string]any, omitted int, err error)

// CoordinationRuleSource returns the approval rule that refuses starting and
// instructing workers for a coordinator session now, or nil when none does.
type CoordinationRuleSource func(ctx context.Context, sess *api.Session) (*inject.CoordinationRule, error)

// Workers describes workers in model requests: a worker's own leg context,
// and a coordinator's roster of its workers, one map per worker in roster
// order with how many it left out.
type Workers struct {
	Leg    WorkerContextBuilder
	Roster WorkerRosterSource
	// Rule is asked on every request: it holds as long as the rule stands.
	Rule CoordinationRuleSource
	// Branch reports the isolated branch root for a worker child session.
	Branch func(ctx context.Context, sess *api.Session) (string, bool)
}

// TurnReaderSource derives the Reader of the request a frame projects.
type TurnReaderSource func(ctx context.Context, sess *api.Session, history []api.Message, frame inject.CoordinatorTurnFrame) (prompts.Reader, error)

type AssemblyDeps struct {
	Prompts                 prompts.PromptTemplateEngine
	Injects                 *prompts.InjectRenderer
	WorkspaceRoots          WorkspaceRootsLoader
	ProjectDatabases        func(context.Context, string, string, []map[string]any) []map[string]any
	ProjectOverlayRootPaths ProjectOverlayRootPaths
	SessionView             SessionView
	AgentsMD                AgentsMD
	Limits                  func(context.Context, *api.Session) settings.SessionLimits
	WorkerSummaryMaxChars   func(context.Context, *api.Session) (int, error)
	Agents                  AgentProfileResolver
	Workflows               WorkflowManifestSource
	CoordinatorFrame        inject.CoordinatorTurnFrameSource
	Workers                 Workers
	Deliveries              Deliveries
	PeerReservations        PeerReservationSource
	WorkflowHints           *guidance.HintConfig
	GateFeedback            *feedback.GateFeedbackCatalog
	ScanGuidance            ScanGuidanceHook
	// RepoKnownEmpty reports a measured empty workspace. An unmeasured tree is
	// unknown, not empty.
	RepoKnownEmpty   func(ctx context.Context, workspacePath string) bool
	Board            BoardPrependHook
	BoardOrientReady BoardOrientReadyRecorder
	EnrichHistory    func(sessionID string, history []api.Message) []api.Message
	// TurnReader projects a request through the live turn pipeline; the
	// runtime binds it.
	TurnReader TurnReaderSource
	// ReadMessageWindow reads canonical rows for projections that must not vary
	// with compaction. Unwired, they read the supplied history.
	ReadMessageWindow     inject.MessageWindowReader
	Selection             SelectionSource
	Skills                SkillSource
	ModelVision           func(context.Context, *api.Session) bool
	ImplementSessionState func(ctx context.Context, sess *api.Session) surface.ImplementSessionState
	ExecutionModes        *surface.ExecutionModeStateStore
	WebSearchEnabled      func() bool
	SynthesisEvidence     SynthesisEvidenceSource
	CommandJobs           func(sessionID string) []bgprocess.JobSnapshot
	// HeldCalls lists the session's tool calls held past their foreground wait.
	HeldCalls func(sessionID string) []heldcall.Running
	// TurnSourceBriefs returns each turn's source-change brief, keyed by the
	// message that opened the turn.
	TurnSourceBriefs func(ctx context.Context, sess *api.Session) map[string]inject.SourceChangeBrief
	// EffectivePromptSurface supplies one project-gated skill/environment view.
	EffectivePromptSurface func(ctx context.Context, sess *api.Session) prompts.AgentPromptSurface
}

// SynthesisEvidenceSource supplies evidence_digest blocks and closeout
// observations for wrapup and adjudication.
type SynthesisEvidenceSource interface {
	SynthesisEvidenceForAssembly(ctx context.Context, sess *api.Session, surfaceID string, state surface.ImplementSessionState) (string, *modelcall.CloseoutObservations)
}

// AssemblyEngine builds LLM completion messages with persona, tripartite policy, and run context.
type AssemblyEngine struct {
	// depsAtomic stores immutable wiring snapshots for concurrent turns.
	depsAtomic atomic.Pointer[AssemblyDeps]
	cache      SessionPromptCache
}

func (e *AssemblyEngine) SetDeps(deps AssemblyDeps) {
	if e == nil {
		return
	}
	e.depsAtomic.Store(&deps)
}

// deps returns the current immutable wiring snapshot.
func (e *AssemblyEngine) deps() AssemblyDeps {
	if e == nil {
		return AssemblyDeps{}
	}
	if p := e.depsAtomic.Load(); p != nil {
		return *p
	}
	return AssemblyDeps{}
}

// ResolveSystemPromptTemplate selects the session's system prompt.
func ResolveSystemPromptTemplate(sess *api.Session, agents AgentProfileResolver, coordinatorProfile string) string {
	if sess != nil && strings.TrimSpace(sess.AgentType) != "" && agents != nil {
		if p, err := agents.Get(strings.TrimSpace(sess.AgentType)); err == nil {
			if ref := strings.TrimSpace(p.SystemPromptTemplate); ref != "" {
				return ref
			}
		}
	}
	if cp := strings.TrimSpace(coordinatorProfile); cp != "" && agents != nil {
		if p, err := agents.Get(cp); err == nil {
			if ref := strings.TrimSpace(p.SystemPromptTemplate); ref != "" {
				return ref
			}
		}
	}
	if agents != nil {
		if p, err := agents.Get(orchestration.ProfileCoordinator); err == nil {
			if ref := strings.TrimSpace(p.SystemPromptTemplate); ref != "" {
				return ref
			}
		}
	}
	return defaultCoordinatorPromptTemplate
}

// BuildCompletionMessages assembles the completion prompt.
func (e *AssemblyEngine) BuildCompletionMessages(
	ctx context.Context,
	sess *api.Session,
	history []api.Message,
	turnFrame *inject.CoordinatorTurnFrame,
) (retMsgs []api.Message, retErr error) {
	if e == nil {
		return history, nil
	}
	deps := e.deps()
	prompt, contextAssembler := newAssemblyDomains(deps, &e.cache)
	messages := api.FilterProviderPromptHistory(history)
	liveSignals := api.LiveHostSignalTailMessages(history)
	if deps.Prompts == nil {
		if deps.ScanGuidance != nil {
			messages = deps.ScanGuidance.PrependGuidance(ctx, sess.ID, messages)
		}
		messages = append(messages, liveSignals...)
		return transcript.ProjectFor(contentAudience(sess, e.cache.LoadTurn(sess.ID).SurfaceID), llm.AppendHostSecretRedactionNotice(messages)), nil
	}

	turn := e.cache.LoadTurn(sess.ID)
	if err := contextAssembler.prepareWatchDelivery(ctx, sess, turn); err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil && turn.PendingWatches.DeliveryID != "" && deps.Deliveries.Watches != nil {
			_ = deps.Deliveries.Watches.ReleaseWatches(context.WithoutCancel(ctx), sess.ID, turn.PendingWatches)
			turn.PendingWatches = inject.WatchDelivery{}
		}
	}()

	coordinator := surface.IsCoordinatorSession(sess)
	var err error
	frame := inject.CoordinatorTurnFrame{}
	if turnFrame != nil {
		frame = *turnFrame
		frame.CloseoutObservations = nil
		prompt.seedState(frame.SessionState)
	} else if coordinator && deps.CoordinatorFrame != nil {
		frameCtx, frameSpan := observability.BeginBlockingPhase(ctx, observability.PhaseAssemblyTurnFrame, observability.PhaseOwner{}, nil)
		frame, err = deps.CoordinatorFrame.BuildCoordinatorTurnFrame(frameCtx, sess.ID, sess)
		frameSpan.End(err)
		if err != nil {
			return nil, err
		}
	}
	coordinatorSurface := coordinator && (!frame.Machine.Compiled() || frame.Machine.ProfileID == orchestration.ProfileCoordinator)
	boardBlock := ""
	if coordinator && !sess.IsWorkerChild() {
		boardCtx, boardSpan := observability.BeginBlockingPhase(ctx, observability.PhaseAssemblyBoard, observability.PhaseOwner{}, nil)
		frame, boardBlock, err = contextAssembler.prepareCoordinatorBoard(boardCtx, sess, frame, history, turn)
		boardSpan.End(err)
		if err != nil {
			return nil, err
		}
		// Stamped on the frame so every projection reads one roster.
		frame.Roster = prompt.resolveTurnRoster(ctx, sess, frame, history, turn)
		prompt.stampSessionState(ctx, sess, &frame)
	}
	if turnFrame != nil {
		*turnFrame = frame
	}
	var pendingKickIDs []string
	if turn != nil {
		pendingKickIDs = turn.PendingKickIDs
	}
	prefixCtx, prefixSpan := observability.BeginBlockingPhase(ctx, observability.PhaseAssemblySystemPrefix, observability.PhaseOwner{}, nil)
	rendered, err := prompt.renderSystemPrefix(prefixCtx, sess, frame, history, turn, deps.ModelVision)
	prefixSpan.End(err)
	if err != nil {
		return nil, err
	}

	out := []api.Message{{Role: api.MessageRoleSystem, Content: rendered, ContextPinned: true}}

	// The standing prefix ends after the pre-history injects; its read point
	// survives a rewritten history.
	preHistCtx, preHistSpan := observability.BeginBlockingPhase(ctx, observability.PhaseAssemblyPreHistoryInject, observability.PhaseOwner{}, nil)
	out, prefixIdx := contextAssembler.appendPreHistorySystemInjects(preHistCtx, sess, turn, out, 0)
	preHistSpan.End(nil)
	lastStableIdx := prefixIdx

	policyCtx, policySpan := observability.BeginBlockingPhase(ctx, observability.PhaseAssemblyPolicyChain, observability.PhaseOwner{}, nil)
	policyDelivery, err := contextAssembler.agentsMDChainInject(policyCtx, sess, history, turn)
	policySpan.End(err)
	if err != nil {
		return nil, err
	}
	preHistoryPolicies, tailPolicies := splitPreHistoryAgentsMDPolicies(policyDelivery, contextAssembler.agentsMDIndex(ctx, sess, turn))
	if len(preHistoryPolicies) > 0 {
		out = append(out, preHistoryPolicies...)
		lastStableIdx = len(out) - 1
	}

	tailCtx, tailSpan := observability.BeginBlockingPhase(ctx, observability.PhaseAssemblyTailInjects, observability.PhaseOwner{}, nil)
	tailInjects, closeoutObs, err := contextAssembler.buildTailSystemInjects(
		tailCtx, sess, coordinatorSurface, frame, pendingKickIDs, history, turn, tailPolicies,
	)
	tailSpan.End(err)
	if err != nil {
		return nil, err
	}
	frame.CloseoutObservations = closeoutObs
	if turnFrame != nil {
		turnFrame.CloseoutObservations = closeoutObs
	}

	if deps.EnrichHistory != nil {
		messages = deps.EnrichHistory(sess.ID, messages)
	}
	if coordinator && !sess.IsWorkerChild() {
		messages = contextAssembler.interleaveSourceBriefs(ctx, sess, frame, history, turn, messages)
		messages = contextAssembler.interleaveViewContexts(ctx, sess, frame, history, turn, messages)
	}
	messages = contextAssembler.interleaveSkillGuidance(ctx, sess, frame.Machine.ProfileID, frame, history, turn, messages)
	if deps.ScanGuidance != nil {
		out = append(out, deps.ScanGuidance.PrependGuidance(ctx, sess.ID, messages)...)
	} else {
		out = append(out, messages...)
	}
	out = llm.AppendHostSecretRedactionNotice(out)
	// Cached prefixes extend through stable history.
	if len(out) > 0 {
		lastStableIdx = len(out) - 1
	}

	// Dynamic host state follows cached history.
	out = append(out, tailInjects...)
	out = append(out, liveSignals...)

	// Volatile worker context follows cached history.
	if sess.IsWorkerChild() && deps.Workers.Leg != nil {
		legMsgs, err := contextAssembler.appendWorkerLegInject(ctx, sess, turn)
		if err != nil {
			return nil, err
		}
		out = append(out, legMsgs...)
	}

	if boardBlock != "" {
		out = append(out, api.Message{ID: hostmarker.BoardBlockID, Role: api.MessageRoleSystem, Content: boardBlock})
	}

	out = contextAssembler.appendExecutionState(ctx, sess, coordinatorSurface, frame, history, turn, out)

	markPromptCacheBreakpoints(out, prefixIdx, lastStableIdx)

	turn.Iteration++
	return transcript.ProjectFor(contentAudience(sess, turn.SurfaceID), deduplicateProjectGuidance(out)), nil
}

// contentAudience selects the notice's account of tool-step text, the same split
// publication makes: workers and non-publishing surfaces keep that text private.
func contentAudience(sess *api.Session, surfaceID string) transcript.ContentAudience {
	if sess != nil && !sess.IsWorkerChild() && surface.PublishesMidTurnText(surfaceID) {
		return transcript.AudiencePublisher
	}
	return transcript.AudiencePrivate
}

// markPromptCacheBreakpoints marks each stable boundary a provider may cache
// up to: the end of the standing prefix and the end of stable history. With
// no history the one boundary closes the standing prefix.
func markPromptCacheBreakpoints(out []api.Message, standingIdx, historyIdx int) {
	mark := func(idx int, tier api.PromptCacheTier) {
		if idx >= 0 && idx < len(out) && out[idx].PromptCacheBreakpoint == api.PromptCacheTierNone {
			out[idx].PromptCacheBreakpoint = tier
		}
	}
	mark(standingIdx, api.PromptCacheTierStanding)
	mark(historyIdx, api.PromptCacheTierHistory)
}

// BeginPromptTurn starts a cached assembly turn for sessionID.
func (e *AssemblyEngine) BeginPromptTurn(sessionID string, pendingKickIDs ...string) {
	if e != nil {
		e.cache.BeginTurn(sessionID, pendingKickIDs...)
	}
}

// EndPromptTurn clears cached assembly state for sessionID.
func (e *AssemblyEngine) EndPromptTurn(sessionID string) {
	if e == nil {
		return
	}
	deps := e.deps()
	turn := e.cache.LoadTurn(sessionID)
	if turn.PendingWatches.DeliveryID != "" && deps.Deliveries.Watches != nil {
		_ = deps.Deliveries.Watches.ReleaseWatches(context.Background(), sessionID, turn.PendingWatches)
		turn.PendingWatches = inject.WatchDelivery{}
	}
	if family := strings.TrimSpace(turn.CurrentExecutionModeFamily); family != "" {
		deps.ExecutionModes.Save(sessionID, family)
	}
	e.cache.EndTurn(sessionID)
}

// ReleasePendingWatches releases any uncommitted watch batch reserved for sessionID.
func (e *AssemblyEngine) ReleasePendingWatches(ctx context.Context, sessionID string) error {
	if e == nil {
		return nil
	}
	deps := e.deps()
	turn := e.cache.LoadTurn(sessionID)
	if turn.PendingWatches.DeliveryID == "" || deps.Deliveries.Watches == nil {
		return nil
	}
	err := deps.Deliveries.Watches.ReleaseWatches(context.WithoutCancel(ctx), sessionID, turn.PendingWatches)
	turn.PendingWatches = inject.WatchDelivery{}
	return err
}

// PushModeTransitionCause records an explicit execution-mode entry for the active turn.
func (e *AssemblyEngine) PushModeTransitionCause(sessionID string, cause surface.ModeTransitionCause) {
	if e != nil {
		e.cache.PushModeTransitionCause(sessionID, cause)
	}
}

// SetTurnSurfaceID records the coordinator surface for the active prompt turn.
func (e *AssemblyEngine) SetTurnSurfaceID(sessionID, surfaceID string) {
	if e != nil {
		e.cache.SetTurnSurfaceID(sessionID, surfaceID)
	}
}

// TurnSurfaceID returns the coordinator surface for the active prompt turn.
func (e *AssemblyEngine) TurnSurfaceID(sessionID string) string {
	if e == nil {
		return ""
	}
	return e.cache.TurnSurfaceID(sessionID)
}

// Cache exposes the assembly turn cache (tests).
func (e *AssemblyEngine) Cache() *SessionPromptCache {
	if e == nil {
		return &SessionPromptCache{}
	}
	return &e.cache
}

// CommitTurnContext advances delivered findings and messages only after a
// successful response to a request that carried delivered. Each feed keeps its
// own cursor.
func (e *AssemblyEngine) CommitTurnContext(ctx context.Context, sessionID, responseID string, delivered []api.Message) error {
	deps := e.deps()
	turn := e.cache.LoadTurn(sessionID)
	if recorder := deps.Deliveries.SiblingNotes; recorder != nil && (len(turn.PendingSiblingNotes) > 0 || turn.LastSeenSiblingNoteID != 0) {
		if err := recorder.CommitSiblingNotes(ctx, sessionID, responseID, turn.LastSeenSiblingNoteID, turn.PendingSiblingNotes); err != nil {
			return err
		}
	}
	if recorder := deps.Deliveries.Messages; recorder != nil {
		if pending := slices.Concat(turn.PendingMessages, QueriedMessages(delivered)); len(pending) > 0 {
			if err := recorder.CommitMessages(ctx, sessionID, responseID, pending); err != nil {
				return err
			}
		}
		turn.PendingMessages = nil
	}
	if recorder := deps.Deliveries.Watches; recorder != nil && turn.PendingWatches.DeliveryID != "" {
		if err := recorder.CommitWatches(ctx, sessionID, turn.PendingWatches); err != nil {
			return err
		}
		turn.PendingWatches = inject.WatchDelivery{}
	}
	return nil
}
