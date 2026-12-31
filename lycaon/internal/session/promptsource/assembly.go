package promptsource

import (
	"context"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/repoinfo"
	sessioncatalog "github.com/lycaon/lycaon/internal/session/catalog"
	"github.com/lycaon/lycaon/internal/session/closeoutassembly"
	sessionlimits "github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/loading"
	"github.com/lycaon/lycaon/internal/session/policyindex"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/sourcebrief"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/session/toolpresentation"
	"github.com/lycaon/lycaon/internal/session/turnguards"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/webresearch"
	"github.com/lycaon/lycaon/pkg/api"
)

type AssemblyWorkflow struct {
	Manifests   assembly.WorkflowManifestSource
	Orientation assembly.BoardOrientReadyRecorder
}

type Assembly struct {
	Workflow AssemblyWorkflow
	Messages inject.MessageWindowReader
	Briefs   *sourcebrief.Service
	Catalog  *sessioncatalog.Service
	Closeout *closeoutassembly.Service
	Feedback *feedback.GateFeedbackCatalog
	Frame    inject.CoordinatorTurnFrameSource
	Guards   *turnguards.Service
	Hints    *guidance.HintConfig
	Limits   *sessionlimits.Service
	Loading  *loading.Service
	Model    *Model
	Notes    *workeroutcomes.Notes
	// MessageDelivery delivers coordinator and worker messages into requests.
	MessageDelivery assembly.MessageDeliveryRecorder
	// WatchDelivery reserves and commits collected watch observations per request.
	WatchDelivery assembly.WatchDeliveryRecorder
	// WorkerRoster lists a coordinator's workers for its requests.
	WorkerRoster  assembly.WorkerRosterSource
	PolicyIndex   *policyindex.Service
	Processes     *processcontrol.Service
	Profiles      *profiles.Service
	Prompts       prompts.PromptTemplateEngine
	Repository    repoinfo.Provider
	Runtime       *coordinator.Runtime
	Scan          assembly.ScanGuidanceHook
	Stash         *toolpresentation.Stash
	State         *workeroutcomes.State
	WebResearch   *webresearch.ConfigStore
	WorkerContext assembly.WorkerContextBuilder
	BriefLimit    func(context.Context, *api.Session) (int, error)
	Workspace     *sessionscope.Service
	Workspaces    *workerworkspace.Service
	ToolContext   *toolcontext.Service
}

func (m *Assembly) Build() assembly.AssemblyDeps {
	rt := m.Runtime
	return assembly.AssemblyDeps{
		Prompts:               m.Prompts,
		Injects:               prompts.NewInjectRenderer(m.Prompts),
		Limits:                m.Limits.Effective,
		WorkerSummaryMaxChars: m.BriefLimit,
		Agents:                m.Profiles.Agents,
		Workflows:             m.Workflow.Manifests,
		CoordinatorFrame:      m.Frame,
		Workers:               assembly.Workers{Leg: m.WorkerContext, Roster: m.WorkerRoster, Branch: m.Workspaces.OnWorkerBranch},
		Deliveries:            assembly.Deliveries{SiblingNotes: m.Notes, Messages: m.MessageDelivery, Watches: m.WatchDelivery},
		PeerReservations:      m.Workspaces,
		ImplementSessionState: m.State.ForSession,
		ExecutionModes:        rt.ExecutionModeStore(),
		WorkflowHints:         m.Hints,
		GateFeedback:          m.Feedback,
		ScanGuidance:          m.Scan,
		RepoKnownEmpty: func(ctx context.Context, workspacePath string) bool {
			return repoinfo.MeasuredEmpty(ctx, m.Repository, workspacePath)
		},
		Board:            rt.Board(),
		BoardOrientReady: m.Workflow.Orientation,
		EnrichHistory: func(sessionID string, history []api.Message) []api.Message {
			if m == nil || m.Stash == nil {
				return history
			}
			return toolpresentation.EnrichHistory(sessionID, history, m.Stash)
		},
		ReadMessageWindow: m.Messages,
		Selection:         m.Loading,
		Skills:            m.Loading,
		WorkspaceRoots: func(ctx context.Context, sess *api.Session) ([]map[string]any, int, string, int) {
			roots, count, activePath, omitted, err := m.Workspace.PromptRootRows(ctx, sess)
			if err != nil {
				return nil, -1, "", 0
			}
			return roots, count, activePath, omitted
		},
		ProjectDatabases:        m.Workspace.ProjectDatabases,
		ProjectOverlayRootPaths: m.Workspace.PromptRoots,
		SessionView:             m.sessionView,
		AgentsMD: assembly.AgentsMD{
			Index: func(ctx context.Context, sess *api.Session, warm bool) assembly.AgentsMDIndex {
				index := m.PolicyIndex.Index(ctx, sess, warm)
				return assembly.AgentsMDIndex{Message: index.Message, RootOnly: index.RootOnly}
			},
			Policies: func(ctx context.Context, sess *api.Session, history []api.Message) (assembly.AgentsMDPolicyDelivery, error) {
				delivery, err := m.PolicyIndex.ResolveCurrent(ctx, sess, history)
				return assembly.AgentsMDPolicyDelivery{Messages: delivery.Messages, ActiveRootID: delivery.ActiveRootID}, err
			},
			RootPolicies: func(ctx context.Context, sess *api.Session) assembly.AgentsMDPolicyDelivery {
				delivery := m.PolicyIndex.ProjectRoot(ctx, sess)
				return assembly.AgentsMDPolicyDelivery{Messages: delivery.Messages, ActiveRootID: delivery.ActiveRootID}
			},
		},
		WebSearchEnabled:  m.WebSearchEnabled,
		SynthesisEvidence: m.Closeout,
		CommandJobs: func(sessionID string) []bgprocess.JobSnapshot {
			if m == nil || m.Processes == nil {
				return nil
			}
			return m.Processes.LedgerJobs(sessionID)
		},
		HeldCalls: func(sessionID string) []heldcall.Running {
			if m == nil {
				return nil
			}
			return m.Processes.Held.Ledger(sessionID)
		},
		TurnSourceBriefs:       m.Briefs.Recorded,
		ModelVision:            m.Model.Vision,
		EffectivePromptSurface: m.PromptSurface,
	}
}
func (m *Assembly) PromptSurface(ctx context.Context, sess *api.Session) (prompts.AgentPromptSurface, error) {
	if m == nil || sess == nil {
		return prompts.AgentPromptSurface{}, nil
	}
	profileID, err := m.Profiles.PromptToolProfile(ctx, sess)
	if err != nil {
		return prompts.AgentPromptSurface{}, err
	}
	machine, err := m.Profiles.CompileMachine(ctx, sess, profileID)
	if err != nil {
		return prompts.AgentPromptSurface{}, err
	}
	surface := machine.Surface
	if m.ToolContext != nil {
		surface.SessionScratchDir = m.ToolContext.ScratchDir(ctx, sess)
		surface.Fingerprint = surface.CacheFingerprint()
	}
	return surface, nil
}

func (m *Assembly) WebSearchEnabled() bool {
	return m.WebResearch == nil || m.WebResearch.SearchEnabled()
}

// sessionView is the session's catalog with each tool profile's command
// effects narrowed by the session posture, as the sandbox admits them.
func (m *Assembly) sessionView(ctx context.Context, sess *api.Session) *catalogview.View {
	view := m.Catalog.ViewForSession(ctx, sess)
	if view == nil || sess == nil {
		return view
	}
	return view.WithToolProfiles(m.Profiles.ConstrainCommandProfiles(ctx, sess.ID, view.ToolProfiles))
}
