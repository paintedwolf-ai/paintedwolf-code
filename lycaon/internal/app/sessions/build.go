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
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/harnessfixture"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/loopguard"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolvocab"
)

// Dependencies defines the required inputs to build the session manager.
type Dependencies struct {
	Storage           *persistence.Runtime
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
	records := recordcommits.New(deps.Storage.Database, db.New(deps.Storage.Database), recordcommits.Options{Roots: mgr.Workspace.RecordRoots()})
	mgr.Stops.SetRecordStop(records)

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
		// An interrupted call's result says what its record commits changed, so
		// they settle before that result is written.
		if err := deps.RegisterRecovery(bootrecovery.Entry{
			Name: "record-commits", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
			Run: records.RecoverAll,
		}); err != nil {
			return nil, err
		}
		if err := deps.RegisterRecovery(bootrecovery.Entry{
			Name: "python-changes", Kind: bootrecovery.KindJournal, Phase: bootrecovery.PhaseServe,
			After: []string{"tool-invocations"},
			Run:   deps.Execution.Host.Commands.FinishPythonChanges,
		}); err != nil {
			return nil, err
		}
		if err := deps.RegisterRecovery(bootrecovery.Entry{
			Name: "process-runs", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseBuild,
			Run: mgr.Processes.Runs.RecoverLost,
		}); err != nil {
			return nil, err
		}
		if err := deps.RegisterRecovery(bootrecovery.Entry{
			Name: "transcript-invocations", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
			After: []string{"tool-invocations", "session-turns", "python-changes", "record-commits"},
			Run:   mgr.Stops.Recovery.RecoverSettledToolResults,
		}); err != nil {
			return nil, err
		}
		if err := deps.RegisterRecovery(bootrecovery.Entry{
			Name: "answered-turns", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
			After: []string{"session-turns"},
			Run:   func(c context.Context) error { return mgr.Runner.FinishAnsweredTurns(c, "") },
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
		Files: ledger.History, Comparison: ledger.Comparisons, Git: ledger.Git, Authorship: ledger.Walk, Windows: ledger.Commands, Tree: session.OverlayTree{StateRoot: deps.Storage.Directory}, Reads: deps.Storage.Sessions.Evidence,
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
	if deps.Settings.Service != nil && deps.Settings.Service.Approvals != nil {
		folderCtx := context.WithoutCancel(ctx)
		deps.Settings.Service.Approvals.SetProjectFolders(func(projectID string) []projectroot.RootRef {
			roots, err := mgr.Workspace.ProjectRoots(folderCtx, projectID)
			if err != nil {
				return nil
			}
			return roots
		})
	}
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
	bindPythonChanges(mgr, deps)
	if err := mgr.Workspace.BindDatabases(ctx, folders, deps.Execution.Host.Boundary); err != nil {
		return nil, fmt.Errorf("restore session database reservations: %w", err)
	}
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
	mgr.ReaderFacts.RecordServices = records.Services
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

	WireSessionToolSources(mgr, deps.Execution.Host, deps.Settings.HostResources)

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
		Scratch:      folders,
		Invocations:  invocations,
		Records:      records,
	}, nil
}

// WireSessionToolSources binds profile, tool metadata, approval, and skill
// sources between mgr and host.
func WireSessionToolSources(mgr *session.Host, host *toolhost.Runtime, hostResources *hostresources.Service) {
	if host != nil && host.Boundary != nil {
		host.Boundary.SetProfileSource(func(ctx context.Context, sessionID string) []sandbox.ToolProfile {
			view := mgr.Catalog.ViewForSessionID(ctx, sessionID)
			if view == nil {
				return nil
			}
			return mgr.Profiles.ConstrainCommandProfiles(ctx, sessionID, view.ToolProfiles)
		})
		if host.Executor != nil {
			mgr.ToolPolicy.SetApprovedSockets(host.Executor.Capabilities.ApprovedSockets)
			host.Executor.Metadata.SetListingProfile(host.Boundary.WithListingProfile)
			host.Executor.Metadata.SetToolSchemaSource(func(ctx context.Context, sessionID string) *toolschema.Config {
				view := mgr.Catalog.ViewForSessionID(ctx, sessionID)
				if view == nil || view.Unavailable != nil {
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
		WireSkillServices(mgr, host.Skills)
	}
}

// WireSkillServices binds skill catalog filtering, reader-backed template
// variables, and pack configuration onto skillsSvc for mgr.
func WireSkillServices(mgr *session.Host, skillsSvc *toolhost.SkillServices) {
	if mgr == nil || skillsSvc == nil {
		return
	}
	skillsSvc.SetSkillsCatalog(func(ctx context.Context, tctx tools.ToolContext) ([]skills.Skill, error) {
		roots := make([]string, 0, len(tctx.Source.Roots))
		for _, r := range tctx.Source.Roots {
			if path := strings.TrimSpace(r.Path); path != "" {
				roots = append(roots, path)
			}
		}
		sess, err := mgr.Chats.Get(ctx, tctx.Identity.SessionID)
		if err != nil {
			return nil, fmt.Errorf("read session %q for skills catalog: %w", tctx.Identity.SessionID, err)
		}
		loaded, _, err := mgr.Profiles.EffectiveSkillsForProfile(ctx, sess, tctx.Identity.Agent, roots)
		if err != nil {
			return nil, fmt.Errorf("load skills catalog: %w", err)
		}
		reader := tctx.Turn.Reader
		if !reader.Valid() {
			return nil, fmt.Errorf("skills catalog requires a valid turn reader")
		}
		reachable := make([]skills.Skill, 0, len(loaded))
		for _, skill := range loaded {
			if toolvocab.SkillToolsOfferedForReader(skill, reader) {
				reachable = append(reachable, skill)
			}
		}
		return reachable, nil
	})
	skillsSvc.SetSkillTemplateVars(func(ctx context.Context, tctx tools.ToolContext) (map[string]any, error) {
		reader := tctx.Turn.Reader
		if !reader.Valid() {
			return nil, fmt.Errorf("skill template variables require a valid turn reader")
		}
		return prompts.SkillVars(reader)
	})
	skillsSvc.SetSkillPackConfiguration(
		func(ctx context.Context, tctx tools.ToolContext, packID string) map[string]any {
			view := mgr.Catalog.ViewForSessionID(ctx, tctx.Identity.SessionID)
			if view == nil {
				return nil
			}
			return view.Contributions.SettingsForPack(packID)
		})
}
