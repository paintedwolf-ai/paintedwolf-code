package sessions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/providers"
	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/harnessfixture"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/loopguard"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolvocab"
)

// Dependencies defines the required inputs to build the session manager.
type Dependencies struct {
	Storage           persistence.Runtime
	Catalog           configuration.Catalog
	Providers         providers.Runtime
	Execution         execution.Runtime
	Security          *security.Runtime
	Settings          configuration.Runtime
	Agents            configuration.Agents
	TestSessionLimits *settings.SessionLimits
	RegisterRecovery  func(bootrecovery.Entry) error
	Resources         ResourceTracker
}

// Build creates the session manager, prompt engine, and crash recovery handlers.
func Build(ctx context.Context, deps Dependencies) (_ *Runtime, buildErr error) {
	if configdir.IsHarnessChannel() && deps.Providers.Service != nil {
		preparation, err := harnessfixture.NewPreludeController(deps.Storage.Directory, deps.Storage.Sessions.Transcript)
		if err != nil {
			return nil, err
		}
		deps.Providers.Service.Preparation = preparation
	}

	mgr := session.NewHost(deps.Storage.Sessions, session.Models{Client: deps.Providers.Client, Provider: deps.Providers.Service, Limits: deps.Settings.SessionLimits, Cost: deps.Providers.Costs}, deps.Execution.Registry)
	if deps.Resources != nil {
		deps.Resources.Track("session-host", 21, func(c context.Context) error {
			mgr.BeginEngineShutdown()
			return mgr.WaitForEngineShutdown(c)
		})
	}
	deps.Security.BindRemember(mgr.ToolPolicy.SetRememberSecrets)
	if err := deps.Execution.TurnSources.Bind(mgr.Coordinator.Loading); err != nil {
		return nil, err
	}
	mgr.ToolPolicy.SetMintedCredentialSource(deps.Security.Detections.MintedCredentialSource)
	invocations := invocation.NewSQLRecorder(deps.Storage.Database)
	invocations.SetRoots(mgr.Workspace.DisplayRoots)
	mgr.SetInvocationRecorder(invocations)
	outcomes := invocation.NewOutcomeStore(deps.Storage.Database, deps.Storage.Directory)
	outcomeAuth := newOutcomeAuthorizer(deps.Storage.Sessions, mgr)
	mgr.SetInvocationOutcomes(outcomes)
	mgr.SetInvocationOutcomeAuthorizer(outcomeAuth)
	mgr.ToolContext.SetScratchExport(scratchexport.NewService(
		scratchexport.NewSessionQuota(256<<20),
		invocation.NewScratchExportOutcomeAdapter(outcomes),
	))

	if deps.RegisterRecovery != nil {
		if err := deps.RegisterRecovery(bootrecovery.Entry{
			Name: "tool-invocations", Kind: bootrecovery.KindJournal, Phase: bootrecovery.PhaseBuild,
			Run: func(c context.Context) error {
				_, err := invocations.InterruptRunning(c)
				return err
			},
		}); err != nil {
			return nil, err
		}
		if err := deps.RegisterRecovery(bootrecovery.Entry{
			Name: "session-turns", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseBuild,
			After: []string{"tool-invocations"},
			Run:   mgr.Stops.Recovery.RecoverOrphanedTurns,
		}); err != nil {
			return nil, err
		}
		if err := deps.RegisterRecovery(bootrecovery.Entry{
			Name: "transcript-invocations", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
			After: []string{"tool-invocations", "session-turns"},
			Run:   mgr.Stops.Recovery.RecoverSettledToolResults,
		}); err != nil {
			return nil, err
		}
	}

	ledger := deps.Storage.SourceLedger
	if deps.RegisterRecovery != nil {
		if err := deps.RegisterRecovery(bootrecovery.Entry{
			Name: "source-command-windows", Kind: bootrecovery.KindJournal, Phase: bootrecovery.PhaseBuild,
			Run: ledger.Commands.RecoverInterruptedWindows,
		}); err != nil {
			return nil, err
		}
	}
	mgr.SetSourceLedger(ledger, ledger, tools.SourceHistory{
		Files: ledger.History, Comparison: ledger.Comparisons, Git: ledger.Git, Authorship: ledger.Walk, Windows: ledger.Commands, Tree: session.OverlayTree{},
	}, ledger.Commands, ledger.Git, ledger.Checkpoints, ledger.Inventory)
	mgr.Profiles.SetAgentRegistry(deps.Agents.Registry)
	mgr.Profiles.SetHostResources(deps.Settings.HostResources)
	if deps.Settings.HostResources != nil && deps.Settings.Service != nil && deps.Settings.Service.Approvals != nil {
		deps.Settings.HostResources.SetPolicyBinder(configuration.HostResourcePolicyBinder(deps.Settings.Service.Approvals, &mgr.Catalog))
	}

	promptLayers := prompts.PromptLayers{
		ModuleRoot: deps.Catalog.ModuleRoot,
		Site:       prompts.SitePromptFilesDir(deps.Catalog.ModuleRoot),
	}
	promptEngine := prompts.NewFileTemplateEngineLayers(promptLayers)
	mgr.SetPromptEngine(promptEngine)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(promptEngine))
	mgr.Profiles.SetPostureRegistry(deps.Agents.Postures)
	mgr.SetProjectRegistry(deps.Storage.Projects)
	mgr.SetDataDir(deps.Storage.Directory)
	folders := scratch.New(deps.Storage.Directory)
	folders.BindNames(deps.Storage.Sessions.Sessions)
	if err := folders.MigrateLegacy(ctx); err != nil {
		if !errors.Is(err, scratch.ErrMigrationPending) || ctx.Err() != nil {
			return nil, fmt.Errorf("migrate session work areas: %w", err)
		}
		slog.WarnContext(ctx, "session work areas awaiting migration", "error", err)
	}
	complete := false
	defer func() {
		if !complete {
			if err := mgr.Workspace.CloseDatabases(); err != nil {
				buildErr = errors.Join(buildErr, err)
			}
		}
	}()
	if err := mgr.Workspace.BindDatabases(ctx, folders, deps.Execution.Host.Boundary); err != nil {
		return nil, fmt.Errorf("restore session database reservations: %w", err)
	}
	mgr.Workspace.BindDatabasePython(func() bool { return deps.Execution.Host.Commands.PortablePython().WorkspaceAvailable() }, mgr.ToolContext.DatabasePythonReady)
	mgr.SetScratchFolders(folders)
	if deps.Storage.Sessions != nil {
		deps.Storage.Sessions.SetDataDir(deps.Storage.Directory)
	}
	mgr.SetDoomLoopGuard(loopguard.NewMemoryDoomLoopGuard())
	mgr.SetRejectFormatter(deps.Execution.Rejections)
	mgr.Coordinator.Guards.SetRuntimeRules(loadProfileRuntimeRules())
	if err := progress.InitProgressGatedTools(); err != nil {
		return nil, fmt.Errorf("init progress-gated tools: %w", err)
	}
	mgr.Coordinator.Guards.SetToolMetadata(deps.Execution.Host.Executor.Metadata)
	mgr.ReaderFacts.PythonServices = deps.Execution.Host.Executor.Metadata.PythonServices
	mgr.Profiles.SetCommandExternalHidden(deps.Execution.Host.Executor.Metadata.CommandExternalHidden)
	if deps.Settings.Service != nil {
		if deps.TestSessionLimits == nil {
			mgr.Limits.SetProvider(settings.ProjectLimitsAdapter{Store: deps.Settings.Service.Limits})
		}
		mgr.SetEffectiveCatalogDeps(deps.Catalog.ModuleRoot, deps.Catalog.Effective, deps.Settings.Service.TrustSurfaces)
		mgr.Profiles.SetSkillsGate(deps.Settings.ProjectSurfaceGate(projectcontrib.SurfaceSkills, deps.Storage.Projects))
		mgr.Profiles.SetApprovals(deps.Settings.Service.Approvals)
	}
	if deps.Catalog.ViewCache != nil {
		mgr.Catalog.SetCatalogViewCache(deps.Catalog.ViewCache)
	}

	wireSessionToolSources(mgr, deps.Execution.Host, deps.Settings.HostResources)

	if err := deps.Security.BuildAuthorization(deps.Catalog.ModuleRoot, deps.Agents.ToolProfiles, deps.Settings.Service.Approvals, deps.Execution.Host.Authority.ApprovalGate, deps.Execution.Host.Registry.List, mgr.Profiles.ResolveToolAccess); err != nil {
		return nil, err
	}
	mgr.Runner.Authorization.SetSealer(deps.Security.Authority.Sealer)
	if compactor, err := loadCompactor(deps.Providers.Service, deps.Providers.Costs); err == nil && compactor != nil {
		mgr.Runner.History.SetCompactor(compactor)
	}

	complete = true
	return &Runtime{
		Manager:      mgr,
		Store:        deps.Storage.Sessions,
		PromptEngine: promptEngine,
		Invocations:  invocations,
		Outcomes:     outcomes,
		OutcomeAuth:  outcomeAuth,
	}, nil
}

// newOutcomeAuthorizer builds the production target-aware authorization callback
// for durable invocation outcomes, capturing one policy engine instance per check.
func newOutcomeAuthorizer(sessionsStore *store.Repositories, mgr *session.Host) invocation.OutcomeAuthorizer {
	return func(c context.Context, tuple invocation.OutcomeTuple) error {
		if sessionsStore == nil || sessionsStore.Sessions == nil ||
			mgr == nil || mgr.Coordinator == nil || mgr.Coordinator.Guards == nil {
			return invocation.ErrOutcomeUnauthorized
		}
		pol := mgr.Coordinator.Guards.Policy()
		if pol == nil {
			return invocation.ErrOutcomeUnauthorized
		}
		sess, err := sessionsStore.Sessions.Get(c, tuple.SessionID)
		if err != nil || sess == nil || sess.ProjectID != tuple.ProjectID {
			return invocation.ErrOutcomeUnauthorized
		}
		target := strings.TrimSpace(tuple.TargetHandle)
		if target == "" {
			return invocation.ErrOutcomeUnauthorized
		}
		var op string
		opArgs := map[string]any{}
		recParams := map[string]any{}
		switch tuple.ViewName {
		case "job.output":
			op = "command_output"
			opArgs["handle"] = target
			opArgs["cursor"] = "0"
			recParams["handle"] = target
			recParams["cursor"] = "0"
		case "terminal.output":
			op = "terminal_read"
			opArgs["id"] = target
			recParams["id"] = target
		default:
			return invocation.ErrOutcomeUnauthorized
		}
		recArgs := map[string]any{"record": map[string]any{"view": tuple.ViewName, "params": recParams}}
		if err := pol.EvaluateInvoke(c, sess, "recall", recArgs); err != nil {
			return invocation.ErrOutcomeUnauthorized
		}
		if err := pol.EvaluateInvoke(c, sess, op, opArgs); err != nil {
			return invocation.ErrOutcomeUnauthorized
		}
		return nil
	}
}

func wireSessionToolSources(mgr *session.Host, host *toolhost.Runtime, hostResources *hostresources.Service) {
	if host != nil && host.Boundary != nil {
		host.Boundary.SetProfileSource(func(ctx context.Context, sessionID string) []sandbox.ToolProfile {
			view := mgr.Catalog.ViewForSessionID(ctx, sessionID)
			if view == nil {
				return nil
			}
			return mgr.Profiles.ConstrainCommandProfiles(ctx, sessionID, view.ToolProfiles)
		})
		if host.Executor != nil {
			host.Executor.Metadata.SetListingProfile(host.Boundary.WithListingProfile)
			host.Executor.Metadata.SetToolSchemaSource(func(ctx context.Context, sessionID string) *toolschema.Config {
				view := mgr.Catalog.ViewForSessionID(ctx, sessionID)
				if view == nil {
					return nil
				}
				return view.ToolSchemas
			})
		}
	}
	if host != nil {
		host.Authority.SetApprovalRuleSource(&mgr.Catalog)
		if hostResources != nil {
			host.Executor.Network.SetHostResourceConnectionSource(hostResources.ResolveAction)
			host.Executor.Network.SetExecutableAlternatesSource(hostResources.ExecutableAlternates)
			mgr.ToolPolicy.SetSocketResources(func(ctx context.Context, projectID string, paths []string) []string {
				return hostResources.ResourcesForSockets(ctx, hostresources.ProjectContext{ID: projectID}, paths)
			})
		}
		host.Skills.SetSkillsCatalog(func(ctx context.Context, tctx tools.ToolContext) []skills.Skill {
			roots := make([]string, 0, len(tctx.Source.Roots))
			for _, r := range tctx.Source.Roots {
				if path := strings.TrimSpace(r.Path); path != "" {
					roots = append(roots, path)
				}
			}
			sess, _ := mgr.Chats.Get(ctx, tctx.Identity.SessionID)
			loaded, _ := mgr.Profiles.EffectiveSkillsForProfile(ctx, sess, tctx.Identity.Agent, roots)
			reader := tctx.Turn.Reader
			if !reader.Valid() {
				return nil
			}
			reachable := make([]skills.Skill, 0, len(loaded))
			for _, skill := range loaded {
				if toolvocab.SkillToolsOfferedForReader(skill, reader) {
					reachable = append(reachable, skill)
				}
			}
			return reachable
		})
		host.Skills.SetSkillTemplateVars(func(ctx context.Context, tctx tools.ToolContext) map[string]any {
			reader := tctx.Turn.Reader
			if !reader.Valid() {
				return spawn.PolicyTemplateVars()
			}
			vars, err := prompts.SkillVars(reader)
			if err != nil {
				return spawn.PolicyTemplateVars()
			}
			return vars
		})
		host.Skills.SetSkillPackConfiguration(
			func(ctx context.Context, tctx tools.ToolContext, packID string) map[string]any {
				view := mgr.Catalog.ViewForSessionID(ctx, tctx.Identity.SessionID)
				if view == nil {
					return nil
				}
				return view.Contributions.SettingsForPack(packID)
			})
	}
}
