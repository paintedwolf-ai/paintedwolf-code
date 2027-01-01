package promptsource

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/completioncue"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	sessionlimits "github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/loading"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyindex"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/readerfacts"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/turnguards"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/trainingcapture"
	"github.com/lycaon/lycaon/internal/webresearch"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
	ResolveEffectiveMode(context.Context, string) (store.RootAuthority, error)
}

type Transcript interface {
	AppendDraftVersion(ctx context.Context, sessionID, slotID, body, outcomeCode string) (int, error)
	CountDraftVersions(ctx context.Context, sessionID, slotID string) (int, error)
	GetMessage(ctx context.Context, sessionID, messageID string) (api.Message, error)
	GetMessages(ctx context.Context, id string) ([]api.Message, error)
}

type Turns interface {
	AdmitModelResponse(ctx context.Context, sessionID, attemptID string) error
	CheckpointTurn(ctx context.Context, turnID, attemptID string, phase store.TurnPhase, checkpointJSON string) error
	MarkModelOutputProjected(ctx context.Context, outputID string) error
	SettleModelOutput(ctx context.Context, out store.ModelOutput) (store.ModelOutput, error)
	SettledModelOutputIteration(ctx context.Context, attemptID string) (int, error)
	TouchTurnProgress(ctx context.Context, turnID string) error
}

type Evidence interface {
	CommitProgramHTTPProvenance(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) (string, error)
	CommitProgramObservation(ctx context.Context, sessionID, tool string, receipt *api.CommandProgramReceipt, content string, check evidence.DeliveryCheck) (string, error)
	CommitEvidenceToolOutput(ctx context.Context, sessionID, projectDir, toolName string, args map[string]any, output evidence.ToolOutput, artifactID string, check evidence.DeliveryCheck) (string, string, error)
}
type Context struct {
	ActivateAgentWorkflow func(context.Context, string) error
	PolicyIndex           *policyindex.Service
	ReaderFacts           *readerfacts.Resolver
	Batch                 *batchcontrol.Service
	Frame                 inject.CoordinatorTurnFrameSource
	Guards                *turnguards.Service
	Limits                *sessionlimits.Service
	Loading               *loading.Service
	Pages                 *pagesession.Registry
	Policy                *policyfacts.Service
	Processes             *processcontrol.Service
	Profiles              *profiles.Service
	Progress              progress.Store
	Prompts               prompts.PromptTemplateEngine
	Runtime               *coordinator.Runtime
	Sessions              Sessions
	ToolContext           *toolcontext.Service
	Tools                 tools.ToolRegistry
	Verification          *verification.Service
	WebResearch           *webresearch.ConfigStore
	WorkerState           *workeroutcomes.State
	Workspace             *sessionscope.Service
	Workspaces            *workerworkspace.Service
}

func (m *Context) Build() promptloop.ContextDeps {
	rt := m.Runtime
	deps := promptloop.ContextDeps{
		Limits: m.Limits.Effective,
		Tools:  m.Tools,
		ResolveEffectiveMode: func(ctx context.Context, id string) (store.RootAuthority, error) {
			if m.Sessions == nil {
				return store.RootAuthority{}, store.ErrSessionModeUnavailable
			}
			return m.Sessions.ResolveEffectiveMode(ctx, id)
		},
		ActivateAgentWorkflow: m.ActivateAgentWorkflow,
		RefreshRoundMachine:   m.Profiles.CompileMachine,
		Policy:                m.Guards.Policy(),
		ChangeRules:           m.Guards.ChangeRules(),
		ProjectRootCount: func(ctx context.Context, sess *api.Session) (int, error) {
			_, count, _, _, err := m.Workspace.PromptRootRows(ctx, sess)
			return count, err
		},
		CompletionCues: rt.CompletionCues(),
		CompletionCueRules: func(ctx context.Context, sessionID string) *oar.RuleSet {
			return anchor.RegistryFor(ctx, sessionID).Rules()
		},
		PendingProgressCount: func(ctx context.Context, sess *api.Session) (int, bool) {
			if m == nil || m.Progress == nil || sess == nil {
				return 0, false
			}
			root := sessiontree.Root(sess)
			if strings.TrimSpace(root) == "" {
				return 0, false
			}
			snap, err := m.Progress.Snapshot(ctx, root)
			if err != nil || len(snap.Rows) == 0 {
				return 0, false
			}
			return progress.Summarize(snap.Rows).Pending, true
		},
		ConfirmCheckCurrent: func(ctx context.Context, sess *api.Session, check completioncue.CheckFact) bool {
			if m == nil || m.Verification == nil || sess == nil {
				return false
			}
			return m.Verification.CheckMatchesCurrentSource(ctx, sess, check.CheckID, check.SourceRevision, check.SourceRootDigest)
		},
		HostFacts:           m.ReaderFacts.HostFacts,
		LoadedTools:         m.Loading.LoadedTools,
		RequiredLoadedTools: m.Loading.RequiredLoadedTools,
		OfferOrder:          m.Loading.OfferOrder,
		RecordOffered:       m.Loading.RecordOffered,
		JoinControls:        m.Loading.JoinControls,
		StandingActivations: m.Loading.StandingActivations,
		WorkerAffordances: func(ctx context.Context, sess *api.Session, history []api.Message) promptloop.WorkerToolAffordances {
			aff := m.WorkerState.AffordancesForSession(ctx, sess, history)
			return promptloop.WorkerToolAffordances{
				Tools: aff.Tools,
				Roster: tools.TurnWorkerRoster{
					Known:      aff.ObservedKnown,
					Unreadable: aff.ObservationFailed,
					Rounds:     aff.ObservedRounds,
				},
			}
		},
		LiveResources: func(ctx context.Context, sessionID string) toolcontract.ResourcePresence {
			presence := toolcontract.ResourcePresence{}
			if m != nil && m.Processes.Background != nil {
				presence.CommandJobs = m.Processes.Background.HasPipelineHandles(sessionID)
				presence.Terminals = m.Processes.Background.HasPTYHandles(sessionID)
			}
			if m != nil && m.Pages != nil {
				presence.Pages = m.Pages.CountLive(sessionID) > 0
			}
			if m != nil {
				presence.Watches = m.Processes.HasActionableWatches(ctx, sessionID)
			}
			return presence
		},
		BuildMessages:         m.Runtime.BuildCompletionMessages,
		ImplementSessionState: m.WorkerState.ForSession,
		OrchestrateCounts:     m.WorkerState.CountsForSession,
		ContextSurfaceDeps: promptloop.ContextSurfaceDeps{
			RequestStarts:                   m.Batch.RequestStarts,
			PrepareAgentPolicy:              m.PolicyIndex.PrepareBinding,
			CoordinatorSurfaceActivityLabel: surface.LoadCoordinatorSurfaceActivityLabel,
			SetPromptTurnSurface: func(sessionID, surfaceID string) {
				rt.Assembly().SetTurnSurfaceID(sessionID, surfaceID)
			},
			CoordinatorPostureRules: func(ctx context.Context, sess *api.Session) ([]string, error) {
				if sess == nil || sess.Posture == "" {
					return nil, nil
				}
				postures, err := m.Profiles.EffectivePostures(ctx, sess)
				if err != nil || postures == nil {
					return nil, err
				}
				paths, err := postures.RulesPaths(sess.Posture)
				if err != nil {
					return nil, err
				}
				return append([]string(nil), paths...), nil
			},
			OverlayRootPaths: m.Workspace.SettingsRoots,
			ToolObserved:     m.Loading.ObserveToolCall,
			WebSearchEnabled: m.WebSearchEnabled,
			CoordinatorFrame: m.Frame,
			ReconcileStandingTools: func(ctx context.Context, sess *api.Session, permitted []tools.ToolMeta) {
				m.Loading.ReconcileStandingTools(ctx, sess, permitted, m.Tools)
			},
			OnModelFailover: m.Loading.RecordModelFailover,
		},
	}
	deps.RefreshToolContext = func(ctx context.Context, sess *api.Session, machine inject.Machine) (tools.ToolContext, error) {
		profileID := strings.TrimSpace(machine.ProfileID)
		if profileID == "" {
			var err error
			profileID, err = m.Profiles.PromptToolProfile(ctx, sess)
			if err != nil {
				return tools.ToolContext{}, err
			}
		}
		tctx, err := m.ToolContext.Build(ctx, sess, profileID, machine)
		if err != nil {
			return tools.ToolContext{}, err
		}
		return m.Workspaces.Enrich(ctx, sess, tctx)
	}
	deps.MCPAlwaysLoad = func(ctx context.Context, sess *api.Session) map[string]bool {
		if m.Policy.MCP == nil {
			return nil
		}
		projectDir, err := m.Workspace.SettingsPath(ctx, sess)
		if err != nil {
			return nil
		}
		return m.Policy.MCP.ToolLoadingModes(ctx, projectDir)
	}

	if m.Prompts != nil {
		deps.ToolProcedures = m.ToolProcedures
		deps.ToolProcedureInputs = m.ToolProcedureInputs
		deps.PromptSurface = m.PromptSurface
	}
	return deps
}

// ToolProcedures renders the standing procedures of the tools reader offers.
func (m *Context) ToolProcedures(ctx context.Context, sess *api.Session, reader prompts.Reader) (string, error) {
	return inject.RenderToolProceduresBlock(ctx, prompts.NewInjectRenderer(m.Prompts), sess.ID, reader)
}

// ToolProcedureInputs lists which of tools participate in standing:host-tool-procedures.
func (m *Context) ToolProcedureInputs(ctx context.Context, reader prompts.Reader, tools []string) ([]string, error) {
	return inject.ToolProcedureInputs(ctx, prompts.NewInjectRenderer(m.Prompts), reader, tools)
}

// PromptSurface reports the host facts that shaped a request offering these
// tools: their turn-load sources, the procedure units they attached, the skill
// the turn read and the decision in effect.
func (m *Context) PromptSurface(ctx context.Context, sess *api.Session, reader prompts.Reader, offered []string) (trainingcapture.PromptSurface, error) {
	surface := trainingcapture.PromptSurface{Tools: []trainingcapture.OfferedTool{}, Units: []trainingcapture.RenderedUnit{}}
	var standing turnload.Standing
	if m.Loading != nil && m.Loading.Ledger != nil {
		standing = m.Loading.Ledger.Standing(sess.ID)
	}
	loads := make(map[string]turnload.Load, len(standing.Tools))
	for _, load := range standing.Tools {
		loads[load.Tool] = load
	}
	offeredSet := make(map[string]bool, len(offered))
	for _, name := range offered {
		offeredSet[name] = true
		tool := trainingcapture.OfferedTool{Tool: name, Source: "standing"}
		if load, ok := loads[name]; ok {
			tool.Source, tool.With = string(load.Source), load.With
		}
		surface.Tools = append(surface.Tools, tool)
	}
	units, err := inject.ToolProcedureUnits(prompts.NewInjectRenderer(m.Prompts), reader)
	if err != nil {
		return surface, err
	}
	for _, unit := range units {
		rendered := trainingcapture.RenderedUnit{ID: unit.ID}
		for _, tool := range unit.Attaches {
			if offeredSet[tool] {
				rendered.AttachedBy = append(rendered.AttachedBy, tool)
			}
		}
		surface.Units = append(surface.Units, rendered)
	}
	if standing.Skill != nil {
		surface.Skill = &trainingcapture.SkillRead{Name: standing.Skill.Name, Tool: standing.Skill.Tool}
	}
	receipt, found, err := m.Loading.LatestDecision(ctx, sess.ID)
	if err != nil {
		return surface, err
	}
	if found {
		surface.TurnLoadReceiptID, surface.Engine, surface.CatalogRevision = receipt.ID, receipt.Engine, receipt.CatalogRevision
	}
	return surface, nil
}

// NextRequestReader projects sess's next model request through the live turn
// pipeline and derives its Reader.
func (m *Context) NextRequestReader(ctx context.Context, sess *api.Session, history []api.Message) (prompts.Reader, error) {
	if m == nil || m.Runtime == nil || sess == nil {
		return prompts.Reader{}, fmt.Errorf("next request reader: runtime not configured")
	}
	profileID, err := m.Profiles.PromptToolProfile(ctx, sess)
	if err != nil {
		return prompts.Reader{}, err
	}
	frame := inject.CoordinatorTurnFrame{}
	frame.Machine.ProfileID = profileID
	return m.Runtime.TurnReader(ctx, sess, history, frame)
}

func (m *Context) WebSearchEnabled() bool {
	return m.WebResearch == nil || m.WebResearch.SearchEnabled()
}

// AllowedAgents resolves sess's active workflow run and returns its declared
// dispatch roster without taking a session-state reading.
func (m *Context) AllowedAgents(ctx context.Context, sess *api.Session) ([]string, error) {
	if m == nil || sess == nil || m.Frame == nil {
		return nil, nil
	}
	frame, err := m.Frame.BuildCoordinatorTurnFrame(ctx, sess.ID, sess)
	if err != nil {
		return nil, err
	}
	return frame.RunContext.AllowedAgents, nil
}

// RunContext reports the chat's workflow run. A run that cannot continue or
// whose host hold is unread is reported as the run it is, so that a person can
// open its chat and leave it; another failed read is an error.
func (m *Context) RunContext(ctx context.Context, sessionID string) (api.CoordinatorRunContext, error) {
	if m == nil || m.Sessions == nil {
		return api.CoordinatorRunContext{}, fmt.Errorf("session store not configured")
	}
	sess, err := m.Sessions.Get(ctx, sessionID)
	if err != nil {
		return api.CoordinatorRunContext{}, err
	}
	if m.Frame == nil {
		return api.CoordinatorRunContext{}, nil
	}
	frame, err := m.Frame.BuildCoordinatorTurnFrame(ctx, sessionID, sess)
	var unreadHold *runstate.HostHoldUnreadError
	if err != nil && !runstate.RunCannotContinue(err) && !errors.As(err, &unreadHold) {
		return api.CoordinatorRunContext{}, err
	}
	runCtx := frame.RunContext
	state := m.WorkerState.CountsForSession(ctx, sess)
	if wirePhase := batch.ToWirePhase(state.BatchPhase); wirePhase != "" {
		runCtx.BatchPhase = wirePhase
		runCtx.BatchSeq = state.BatchSeq
	}
	return runCtx, nil
}
