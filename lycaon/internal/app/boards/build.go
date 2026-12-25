package boards

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/app/decisions"
	"github.com/lycaon/lycaon/internal/app/eventing"
	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/providers"
	"github.com/lycaon/lycaon/internal/app/scanning"
	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/app/workflows"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repoinfo"
	"github.com/lycaon/lycaon/internal/secretmatch"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	workertools "github.com/lycaon/lycaon/internal/tools/native/workercontrol"
	"github.com/lycaon/lycaon/internal/visualscreen"
	"github.com/lycaon/lycaon/internal/webresearch"
	"github.com/lycaon/lycaon/internal/worker"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
)

// Dependencies holds the domain runtimes and services needed by boards.
type Dependencies struct {
	WebResearchExchange      webresearch.Exchange
	Storage                  persistence.Runtime
	Sessions                 *sessions.Runtime
	Workers                  *workerruntime.Runtime
	Workflows                *workflows.Runtime
	Scanning                 *scanning.Runtime
	Security                 *security.Runtime
	Providers                providers.Runtime
	Execution                execution.Runtime
	Decisions                decisions.Runtime
	Events                   *eventing.Runtime
	Settings                 configuration.Runtime
	Resources                ResourceTracker
	GitMgr                   *git.Manager
	GitStatusCache           *git.StatusCache
	GitRepoSets              *git.RepoSetCache
	WorkersCfg               worker.WorkersConfig
	TestSecretMatcher        *secretmatch.Matcher
	DecodeCompleteLeg        workertools.CompleteLegDecoder
	EnsureSecretCapabilities func() error
}

// New creates an uninitialized boards Runtime bound to the given dependencies.
func New(deps Dependencies) *Runtime {
	return &Runtime{
		deps: deps,
	}
}

// WireBoardAndResearch wires the repository provider, board snapshot builder, and web research subsystems.
func (r *Runtime) WireBoardAndResearch(ctx context.Context) error {
	var err error
	r.RepoProvider = repoinfo.NewProvider(sourcecatalog.Process().Trees, r.repoCatalogRoot, filepath.Join(enginepaths.RepoOrientationRootUnder(r.deps.Storage.Directory), "v1"))
	provider := r.RepoProvider
	settled, endSettled := context.WithCancel(context.WithoutCancel(ctx))
	r.deps.Resources.Track("repo-provider", 70, func(context.Context) error { endSettled(); return provider.Close() })
	r.deps.Resources.Track("source-catalog", 86, sourcecatalog.Process().Drain)
	sourcecatalog.Process().Trees.SetDeclarationExtractor(projectsource.DefaultDeclarationExtractor())
	r.deps.Sessions.Manager.SetRepoProvider(r.RepoProvider)
	r.deps.Workers.SetRepoProvider(r.RepoProvider)

	r.RepoProvider.SetOnSettled(func(projectDir string) {
		if r.deps.Events.Publisher != nil {
			r.deps.Events.Publisher.PublishBoardForRoot(settled, projectDir)
		}
	})

	promotion := r.deps.Sessions.Manager.Promotion
	promotion.SetRepublish(func(ctx context.Context, projectID, sessionID string) {
		r.deps.Events.Publisher.PublishBoard(ctx, projectID, sessionID)
	})
	promotion.SetObserver(func(ctx context.Context, sessionID string, plan overlayplan.Plan) {
		refused, unknown := refusals(plan)
		r.deps.Events.Agents.ResultsJudged(ctx, sessionID, refused, unknown)
	})
	r.deps.Resources.Track("result-looks", 65, func(context.Context) error { promotion.Close(); return nil })
	r.Snapshot = &board.SnapshotBuilder{
		Tasks:                  r.deps.Workers.Tasks,
		Workflow:               &board.WorkflowRunSource{Runs: r.deps.Workflows.Manager.Store.Runs, Presentation: r.deps.Workflows.Manager.Presentation},
		Repo:                   r.RepoProvider,
		Git:                    r.deps.GitMgr,
		StatusCache:            r.deps.GitStatusCache,
		RepoSets:               r.deps.GitRepoSets,
		Projects:               r.deps.Storage.Projects,
		Scans:                  r.deps.Scanning.Coordinator,
		ScanCompare:            r.deps.Scanning.Coordinator,
		SecurityScanners:       r.deps.Settings.Service.SecurityScanners,
		OverlayGate:            r.deps.Settings.ProjectSurfaceGate(projectcontrib.SurfaceProjectSettings, r.deps.Storage.Projects),
		DefaultExecutionTarget: worker.DefaultExecutionTarget(r.deps.WorkersCfg),
		Cost:                   r.deps.Providers.Costs,
		CostTrackingEnabled: func() bool {
			return r.deps.Settings.Service != nil && r.deps.Settings.Service.Pricing != nil && r.deps.Settings.Service.Pricing.Effective().CostTrackingEnabled
		},
		Worktree:  r.deps.Sessions.Manager.Workspace.BoardWorktree(r.deps.GitMgr),
		MergePlan: promotion.PublishedMergePlan,
	}
	r.deps.Resources.Track("standing-flags", 80, r.Snapshot.Close)

	r.deps.Sessions.Manager.Coordinator.ConfigureBoard(&board.InjectBuilder{SnapshotBuilder: r.Snapshot, Projects: r.deps.Storage.Projects}, board.DefaultInjectFormatter(), r.deps.Sessions.Manager.Promotion)
	r.deps.Sessions.Manager.Coordinator.Runtime.Board().SetChangedSummary(r.deps.Sessions.Manager.Workers.Digests.ChangedSummary)
	r.deps.Sessions.Manager.Coordinator.Runtime.SetIncludeScanLegend(func() bool {
		if r.deps.Settings.Service == nil || r.deps.Settings.Service.SecurityScanners == nil {
			return true
		}
		return r.deps.Settings.Service.SecurityScanners.Effective().Enabled
	})

	if err := board.RegisterBoardTools(r.deps.Execution.Host.Registry, board.ToolDeps{
		Builder:            r.Snapshot,
		PlanWorkers:        r.deps.Workers.Plan.PlanWorkers,
		Findings:           func() findings.Store { return r.Findings },
		RootSession:        r.rootSessionKey,
		OverlayMergePlan:   r.deps.Sessions.Manager.Promotion.MergePlan,
		ActiveReservations: r.deps.Sessions.Manager.Workers.Workspaces.ReservationEntries,
		ChangedSummary:     r.deps.Sessions.Manager.Workers.Digests.ChangedSummary,
	}); err != nil {
		return fmt.Errorf("board tools: %w", err)
	}
	if err := workflowreview.RegisterReadReviewTool(r.deps.Execution.Host.Registry, r.deps.Workflows.Manager.Assignments.View); err != nil {
		return fmt.Errorf("read_review tool: %w", err)
	}
	if r.deps.Sessions != nil && r.deps.Sessions.Manager != nil && r.deps.Sessions.Manager.Workers != nil && r.deps.Sessions.Manager.Workers.Workspaces != nil &&
		r.deps.Workflows != nil && r.deps.Workflows.Manager != nil && r.deps.Workflows.Manager.Store != nil {
		r.deps.Sessions.Manager.Workers.Workspaces.SetReviewAssignments(r.deps.Workflows.Manager.Store.Assignments)
	}

	r.deps.Sessions.Manager.Coordinator.Loading.SetLedger(r.deps.Execution.TurnLoads)
	r.deps.Sessions.Manager.Coordinator.Nudges.SetLedger(r.deps.Execution.TurnLoads)
	r.deps.Sessions.Manager.Coordinator.Loading.SetDecider(r.deps.Decisions.Decider)
	r.deps.Sessions.Manager.Coordinator.Loading.SetSkillBodyRenderer(r.deps.Execution.Host.Skills.RenderSkillBody)

	r.WebRuntime, err = webresearch.WireRuntime(ctx, r.deps.WebResearchExchange)
	if err != nil {
		return fmt.Errorf("web research runtime: %w", err)
	}
	r.WebCreds = r.WebRuntime.Creds
	webCat, webCfg, webReg := r.WebRuntime.Catalog, r.WebRuntime.Config, r.WebRuntime.Registry
	llmReg, llmPol := r.deps.Providers.RegistryPolicy()
	r.WebDiscoverer = webresearch.NewDirectDiscovererFactory(r.WebRuntime.Discovery, r.deps.Storage.WebIndex, webReg, r.WebCreds, webCfg, webCat, r.deps.Decisions.Rerank)
	r.deps.Execution.Host.Web.SetDirectDiscovererFactory(r.WebDiscoverer)

	if r.deps.Storage.WebIndex != nil {
		webReg.AttachQuotaStore(r.deps.Storage.WebIndex)
		r.WebWarmer = webresearch.NewWarmer(r.WebRuntime.Discovery, r.deps.Storage.WebIndex, llmReg, llmPol, webCfg)
		warmer := r.WebWarmer
		r.deps.Resources.Track("web-warmer", 90, func(context.Context) error { warmer.Close(); return nil })
		r.WebWarmer.Cost = r.deps.Providers.Costs
		if r.deps.Providers.Service != nil {
			r.WebWarmer.Plane = r.deps.Providers.Service.Utility
			r.WebWarmer.UtilityCallsEnabled = r.deps.Providers.Service.UtilityCallsEnabled
		}
		r.deps.Sessions.Manager.Chats.Research.SetWarmer(r.WebWarmer)
		r.WarmRunner = &webresearch.WarmRunner{
			W: r.WebWarmer, Roots: r.ProjectRootPaths, ProjectIDForRoot: r.projectIDForRoot, Repo: r.RepoProvider,
			Live: func() bool { return r.deps.Events.Presence.Live() },
		}
	}

	deps := webresearch.ToolDeps{
		Crawler:     r.WebRuntime.Crawler,
		Discovery:   r.WebRuntime.Discovery,
		FetchBudget: r.WebRuntime.FetchBudget,
		Creds:       r.WebCreds,
		Config:      webCfg,
		Catalog:     webCat,
		Registry:    webReg,
		Index:       r.deps.Storage.WebIndex,
		Rerank:      r.deps.Decisions.Rerank,
		SearchWarmHook: func(ctx context.Context, sessionID, toolCallID, query, projectDir string, hitURLs, residualURLs []string, strongHits, maxResults int, directParticipated bool) {
			r.deps.Sessions.Manager.Chats.Research.Search(ctx, sessionID, toolCallID, query, projectDir, hitURLs, residualURLs, strongHits, maxResults, directParticipated)
		},
		FetchWarmHook: func(ctx context.Context, sessionID, toolCallID, pageURL, title, projectDir string) {
			r.deps.Sessions.Manager.Chats.Research.Fetch(ctx, sessionID, toolCallID, pageURL, title, projectDir)
		},
	}

	if sessions := r.deps.Storage.Sessions; sessions != nil {
		deps.AddressOrigin = func(ctx context.Context, sessionID, rawURL string) confine.AddressOrigin {
			return addressOrigin(sessions.Evidence.SessionURLStanding(ctx, sessionID, rawURL))
		}
	}

	if matcher, err := r.deps.Security.LoadMatcher(ctx, r.deps.TestSecretMatcher); err != nil {
		return err
	} else {
		deps.SecretMatcher = matcher
		deps.SecretAsk = r.deps.Security.Ask(r.deps.Execution.Host.Executor.Secrets, r.deps.Execution.Host.Authority.ApprovalsDisabled)
		deps.VisualScreen = visualscreen.NewGate(visualscreen.NewScanner(nil).WithRenderedReferences(browser.RenderLoadsReference), matcher, deps.SecretAsk)
		if r.deps.EnsureSecretCapabilities != nil {
			if err := r.deps.EnsureSecretCapabilities(); err != nil {
				return err
			}
		}
	}

	if err := webresearch.RegisterToolsWithFactory(r.deps.Execution.Host.Registry, deps, r.deps.Execution.Host.Web.DirectFactoryGetter()); err != nil {
		return fmt.Errorf("web research tools: %w", err)
	}
	httpDeps := httpaction.Deps{Boundary: r.deps.Execution.Host.Boundary, SecretMatcher: deps.SecretMatcher, SecretAsk: deps.SecretAsk}
	if capabilities := r.deps.Security.Capabilities(); capabilities != nil {
		httpDeps.Secrets, httpDeps.Jars = capabilities, capabilities.Jars
		httpDeps.ResolveSecrets = capabilities.Resolve
	}
	if err := r.deps.Execution.Host.RegisterHTTP(httpDeps); err != nil {
		return fmt.Errorf("http request tool: %w", err)
	}

	r.deps.Execution.Host.Web.SetWebResearchConfig(webCfg)
	r.deps.Sessions.Manager.SetWebResearchConfig(webCfg)
	return nil
}

func (r *Runtime) repoCatalogRoot(ctx context.Context, rootPath string) (repoinfo.CatalogRoot, bool, error) {
	if r.deps.Storage.Projects == nil {
		return repoinfo.CatalogRoot{}, false, nil
	}
	projects, err := r.deps.Storage.Projects.List(ctx)
	if err != nil {
		return repoinfo.CatalogRoot{}, false, err
	}
	want := filepath.Clean(strings.TrimSpace(rootPath))
	for _, proj := range projects {
		for _, root := range proj.Roots {
			if filepath.Clean(strings.TrimSpace(root.Path)) == want {
				return repoinfo.CatalogRoot{ProjectID: proj.ID, RootID: root.ID}, true, nil
			}
		}
	}
	return repoinfo.CatalogRoot{}, false, nil
}

func (r *Runtime) projectIDForRoot(ctx context.Context, rootPath string) (string, error) {
	if r.deps.Storage.Projects == nil {
		return "", nil
	}
	projects, err := r.deps.Storage.Projects.List(ctx)
	if err != nil {
		return "", err
	}
	want := filepath.Clean(strings.TrimSpace(rootPath))
	for _, proj := range projects {
		for _, root := range proj.Roots {
			if filepath.Clean(strings.TrimSpace(root.Path)) == want {
				return proj.ID, nil
			}
		}
	}
	return "", nil
}

func (r *Runtime) ProjectRootPaths(ctx context.Context) ([]string, error) {
	if r.deps.Storage.Projects == nil {
		return nil, nil
	}
	projects, err := r.deps.Storage.Projects.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for i := range projects {
		out = append(out, project.RootPaths(&projects[i])...)
	}
	return out, nil
}

func (r *Runtime) rootSessionKey(ctx context.Context, sessionID string) string {
	return sessiontree.RootID(ctx, r.deps.Storage.Sessions.Sessions, sessionID)
}

// addressOrigin maps how evidence knows an address onto what a retrieval
// tool may say about requesting it.
func addressOrigin(standing evidence.URLStanding) confine.AddressOrigin {
	switch standing {
	case evidence.URLSource:
		return confine.AddressSource
	case evidence.URLDisplayed:
		return confine.AddressDisplayed
	default:
		return confine.AddressAuthored
	}
}
