package assembly

import (
	"context"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/pkg/api"
)

type promptSurfaceDeps struct {
	Agents                  AgentProfileResolver
	EffectivePromptSurface  func(ctx context.Context, sess *api.Session) prompts.AgentPromptSurface
	ImplementSessionState   func(ctx context.Context, sess *api.Session) surface.ImplementSessionState
	Limits                  func(context.Context, *api.Session) settings.SessionLimits
	ModelVision             func(context.Context, *api.Session) bool
	ExecutionModes          *surface.ExecutionModeStateStore
	Selection               SelectionSource
	ProjectOverlayRootPaths ProjectOverlayRootPaths
	TurnReader              TurnReaderSource
	Prompts                 prompts.PromptTemplateEngine
	RepoKnownEmpty          func(ctx context.Context, workspacePath string) bool
	SessionView             SessionView
	WebSearchEnabled        func() bool
	WorkspaceRoots          WorkspaceRootsLoader
	ProjectDatabases        func(context.Context, string, string, []map[string]any) []map[string]any
	CoordinatorProfile      func(context.Context, string) string
	WorkflowArchive         func(context.Context, string) string
}

type turnContextDeps struct {
	AgentsMD          AgentsMD
	Board             BoardPrependHook
	BoardOrientReady  BoardOrientReadyRecorder
	CommandJobs        func(sessionID string) []bgprocess.JobSnapshot
	CoordinatorFrame   inject.CoordinatorTurnFrameSource
	CoordinationDenied func(ctx context.Context, sess *api.Session) (inject.CoordinationDeniedNotice, bool, error)
	GateFeedback       *feedback.GateFeedbackCatalog
	HeldCalls         func(sessionID string) []heldcall.Running
	Injects           *prompts.InjectRenderer
	PeerReservations  PeerReservationSource
	ReadMessageWindow inject.MessageWindowReader
	Deliveries        Deliveries
	SkillPointer      func(sessionID string) *turnload.SkillRank
	SkillPreload      func(sessionID string) *turnload.SkillPreload
	SynthesisEvidence SynthesisEvidenceSource
	TurnSourceBriefs  func(ctx context.Context, sess *api.Session) map[string]inject.SourceChangeBrief
	Workers           Workers
	WorkflowHints     *guidance.HintConfig
	WorkflowArchive   func(context.Context, string) string
	PromptConfigured  bool
}

type promptProjection interface {
	commandJobsReader(context.Context, *api.Session, bool, inject.CoordinatorTurnFrame, []api.Message, *TurnAssemblyScratch) (prompts.Reader, map[string]any, error)
	coordinatorProfile(context.Context, *api.Session, inject.CoordinatorTurnFrame, []api.Message, *TurnAssemblyScratch) (surface.TurnProfile, surface.ImplementSessionState)
	invalidateState()
	loadExecutionModeState(string) surface.ExecutionModeState
	loadedTools(*api.Session) map[string]bool
	resolveTurnRoster(context.Context, *api.Session, inject.CoordinatorTurnFrame, []api.Message, *TurnAssemblyScratch) *inject.AgentRoster
	sessionCatalogView(context.Context, *api.Session) *catalogview.View
	sessionState(context.Context, *api.Session) surface.ImplementSessionState
	stampCurrentState(*inject.CoordinatorTurnFrame)
	taskOffered(*api.Session, string, int) bool
	toolAddressable(context.Context, *api.Session, inject.CoordinatorTurnFrame, []api.Message, *TurnAssemblyScratch, string) bool
	turnReader(context.Context, *api.Session, inject.CoordinatorTurnFrame, []api.Message, *TurnAssemblyScratch) (prompts.Reader, error)
	workerTurnReader(context.Context, *api.Session, inject.CoordinatorTurnFrame, *TurnAssemblyScratch) (prompts.Reader, error)
	workspaceRootsForTurn(context.Context, *api.Session, *TurnAssemblyScratch) ([]map[string]any, int, string, int, bool)
}

func newAssemblyDomains(snapshot AssemblyDeps, cache *SessionPromptCache) (*promptSurface, *turnContextAssembler) {
	surfaceDeps := promptSurfaceDeps{
		Agents:                  snapshot.Agents,
		EffectivePromptSurface:  snapshot.EffectivePromptSurface,
		ImplementSessionState:   snapshot.ImplementSessionState,
		Limits:                  snapshot.Limits,
		ModelVision:             snapshot.ModelVision,
		ExecutionModes:          snapshot.ExecutionModes,
		Selection:               snapshot.Selection,
		ProjectOverlayRootPaths: snapshot.ProjectOverlayRootPaths,
		TurnReader:              snapshot.TurnReader,
		Prompts:                 snapshot.Prompts,
		RepoKnownEmpty:          snapshot.RepoKnownEmpty,
		SessionView:             snapshot.SessionView,
		WebSearchEnabled:        snapshot.WebSearchEnabled,
		WorkspaceRoots:          snapshot.WorkspaceRoots,
		ProjectDatabases:        snapshot.ProjectDatabases,
	}
	if workflows := snapshot.Workflows; workflows != nil {
		surfaceDeps.CoordinatorProfile = func(ctx context.Context, sessionID string) string {
			manifest, ok := workflows.ActiveManifest(ctx, sessionID)
			if !ok {
				return ""
			}
			return manifest.CoordinatorProfile
		}
		// A retired run reads guidance from its sealed version.
		surfaceDeps.WorkflowArchive = func(ctx context.Context, sessionID string) string {
			manifest, ok := workflows.ActiveManifest(ctx, sessionID)
			if !ok {
				return ""
			}
			return manifest.Archive
		}
	}
	prompt := &promptSurface{deps: surfaceDeps, cache: cache}
	turn := &turnContextAssembler{surface: prompt, deps: turnContextDeps{
		AgentsMD:          snapshot.AgentsMD,
		Board:             snapshot.Board,
		BoardOrientReady:  snapshot.BoardOrientReady,
		CommandJobs:        snapshot.CommandJobs,
		CoordinatorFrame:   snapshot.CoordinatorFrame,
		CoordinationDenied: snapshot.CoordinationDenied,
		GateFeedback:       snapshot.GateFeedback,
		HeldCalls:         snapshot.HeldCalls,
		Injects:           snapshot.Injects,
		PeerReservations:  snapshot.PeerReservations,
		ReadMessageWindow: snapshot.ReadMessageWindow,
		Deliveries:        snapshot.Deliveries,
		SkillPointer:      snapshot.SkillPointer,
		SkillPreload:      snapshot.SkillPreload,
		SynthesisEvidence: snapshot.SynthesisEvidence,
		TurnSourceBriefs:  snapshot.TurnSourceBriefs,
		Workers:           snapshot.Workers,
		WorkflowHints:     snapshot.WorkflowHints,
		WorkflowArchive:   surfaceDeps.WorkflowArchive,
		PromptConfigured:  snapshot.Prompts != nil,
	}}
	return prompt, turn
}
