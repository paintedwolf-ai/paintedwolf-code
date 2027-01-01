package hoststate

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionprofiles "github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkflowState classifies the coordinator's workflow or turn lifecycle slice.
type WorkflowState string

const (
	WorkflowAmbientIdle          WorkflowState = "ambient_idle"
	WorkflowWorkersInFlight      WorkflowState = "workers_in_flight"
	WorkflowPendingOverlays      WorkflowState = "pending_overlays"
	WorkflowInFlightAndDelivered WorkflowState = "in_flight_and_delivered"
	WorkflowActivePhase          WorkflowState = "active_phase"
)

// RootTopology classifies workspace folder attachment and Git root ordering.
type RootTopology string

const (
	RootsNone                     RootTopology = "none"
	RootsSingleGit                RootTopology = "single_git"
	RootsSingleNonGit             RootTopology = "single_nongit"
	RootsSingleExactApproval      RootTopology = "single_exact_approval"
	RootsDraft                    RootTopology = "draft"
	RootsDualGitFirst             RootTopology = "dual_git_first"
	RootsDualNonGitFirst          RootTopology = "dual_nongit_first"
	RootsDualNeitherGit           RootTopology = "dual_neither_git"
	RootsDualActiveSecond         RootTopology = "dual_active_second"
	RootsDualSiblingExactApproval RootTopology = "dual_sibling_exact_approval"
)

// LoadingMode classifies deferred-tool schema activation on a turn.
type LoadingMode string

const (
	LoadingFloorOnly    LoadingMode = "floor_only"
	LoadingPartlyLoaded LoadingMode = "partly_loaded"
	LoadingAllLoaded    LoadingMode = "all_loaded"
)

// TempState classifies session scratch availability.
type TempState string

const (
	TempNone        TempState = "none"
	TempScratchOnly TempState = "scratch_only"
)

// MCPState classifies attached MCP tool declarations on the turn.
type MCPState string

const (
	MCPNone         MCPState = "none"
	MCPReadOnlyHint MCPState = "readonly_hint"
	MCPMutating     MCPState = "mutating"
)

// AllMCPStates returns the sorted MCP attachment domain shared by
// deterministic sweeps, fuzz domains, and HostStateInventory.
func AllMCPStates() []MCPState {
	return []MCPState{MCPMutating, MCPNone, MCPReadOnlyHint}
}

// RootSpec pairs a workspace RootRef with whether that root is a Git repository.
type RootSpec struct {
	Ref    projectroot.RootRef
	HasGit bool
}

// PythonHostClass classifies the portable Python runtime, managed secret
// resolver, and project identity tuple driving PythonHost request authority.
type PythonHostClass string

const (
	PythonHostUnavailable      PythonHostClass = "no_runtime_no_resolver"
	PythonHostNoRuntime        PythonHostClass = "no_runtime_resolver"
	PythonHostNoResolver       PythonHostClass = "runtime_no_resolver"
	PythonHostNoProject        PythonHostClass = "runtime_resolver_no_project"
	PythonHostInstalledProject PythonHostClass = "runtime_resolver_project"
)

// AllPythonHostClasses returns the sorted PythonHost domain shared by
// deterministic sweeps, fuzz domains, and HostStateInventory.
func AllPythonHostClasses() []PythonHostClass {
	return []PythonHostClass{
		PythonHostUnavailable,
		PythonHostNoRuntime,
		PythonHostNoResolver,
		PythonHostNoProject,
		PythonHostInstalledProject,
	}
}

// writableRelations are the record relations whose service the host binds. The
// request Reader tests compare this with the assembled host.
var writableRelations = []recordrelations.Name{
	recordrelations.Workers, recordrelations.PathReservations, recordrelations.Plan, recordrelations.ResultAcknowledgements, recordrelations.SharedFindings,
	recordrelations.StandingWatches,
}

func boundRecordServices() []string {
	services := make([]string, 0, len(writableRelations))
	for _, name := range writableRelations {
		service, err := recordrelations.WriteService(name)
		if err != nil {
			panic(err)
		}
		services = append(services, service)
	}
	return services
}

// PythonHost describes the session inputs and running services used to derive Python request authority.
type PythonHost struct {
	ProjectID string
	Source    toolcontract.PythonSource
	Services  toolcontract.PythonServices
}

// installedPythonProject models the stock host with the packaged interpreter and managed resolver.
func installedPythonProject(rootCount int) PythonHost {
	host := PythonHost{Services: toolcontract.PythonServices{Runtime: true, Resolver: true}}
	if rootCount > 0 {
		host.ProjectID = "fixture-project"
	}
	return host
}

// PythonHostForClass resolves cls into a concrete PythonHost and its canonical class.
// An unset class defaults to installedPythonProject(rootCount).
func PythonHostForClass(cls PythonHostClass, rootCount int) (PythonHost, PythonHostClass) {
	switch cls {
	case PythonHostUnavailable:
		return PythonHost{ProjectID: "fixture-project", Services: toolcontract.PythonServices{Runtime: false, Resolver: false}}, cls
	case PythonHostNoRuntime:
		return PythonHost{ProjectID: "fixture-project", Services: toolcontract.PythonServices{Runtime: false, Resolver: true}}, cls
	case PythonHostNoResolver:
		return PythonHost{ProjectID: "fixture-project", Services: toolcontract.PythonServices{Runtime: true, Resolver: false}}, cls
	case PythonHostNoProject:
		return PythonHost{ProjectID: "", Services: toolcontract.PythonServices{Runtime: true, Resolver: true}}, cls
	case PythonHostInstalledProject:
		return PythonHost{ProjectID: "fixture-project", Services: toolcontract.PythonServices{Runtime: true, Resolver: true}}, cls
	default:
		if rootCount > 0 {
			return installedPythonProject(rootCount), PythonHostInstalledProject
		}
		return installedPythonProject(rootCount), PythonHostNoProject
	}
}

// CoordinatorState captures one requested coordinator fixture and its resolved turn profile.
type CoordinatorState struct {
	PythonHost            PythonHost
	PythonHostClass       PythonHostClass
	ID                    string
	PackOverlayID         string
	SessionMode           api.SessionMode
	Posture               api.SessionPosture
	WorkflowState         WorkflowState
	RequestedSurfaceID    string
	RootTopology          RootTopology
	Loading               LoadingMode
	WebSearch             bool
	Vision                bool
	CommandExternalHidden bool
	ApprovalPosture       gate.Posture
	TempState             TempState
	MCPState              MCPState

	Roots             []RootSpec
	ActiveRootID      string
	RootCount         int
	ProjectChat       bool
	HasGit            bool
	HasAnyGitRoot     bool
	SessionScratchDir string
	SpawnAllowlist    []string

	RunContext        api.CoordinatorRunContext
	PhaseBinding      *PhaseBinding
	ImplementState    surface.ImplementSessionState
	History           []api.Message
	TurnProfile       surface.TurnProfile
	Plan              toolsurface.Plan
	CommandEffects    toolcontract.CommandEffects
	DirectWorkReturns bool
	Loaded            map[string]bool
	Overlay           PackOverlay
	Excluded          bool
	ExcludedReason    string
}

// CoordinatingReadOnly reports whether the coordinator is on an orchestrate-family
// surface that offers command in its plan with command effects that exclude mutation.
func (s CoordinatorState) CoordinatingReadOnly() bool {
	if surfacecatalog.ExecutionMode(s.TurnProfile.SurfaceID) != surfacecatalog.ExecutionModeOrchestrate {
		return false
	}
	if !s.Plan.Addressable("command") {
		return false
	}
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	if err != nil {
		return false
	}
	return !s.CommandEffects.Allows(mutation)
}

type coordinatorSeed struct {
	overlayIdx int
	mode       api.SessionMode
	posture    api.SessionPosture
	wf         WorkflowState
	surfaceID  string
	roots      RootTopology
	loading    LoadingMode
	web        bool
	vision     bool
	extHidden  bool
	approval   gate.Posture
	temp       TempState
	mcp        MCPState
	pythonHost PythonHostClass
	loaded     []string
	binding    *PhaseBinding
}

var (
	coordStatesMu   sync.Mutex
	coordStatesMemo []CoordinatorState
)

// CoordinatorStates generates the deterministic union-of-products coordinator matrix,
// recording both realizable cells and inadmissible cells with production exclusion reasons.
func CoordinatorStates(ctx context.Context) ([]CoordinatorState, error) {
	coordStatesMu.Lock()
	if coordStatesMemo != nil {
		cached := slices.Clone(coordStatesMemo)
		coordStatesMu.Unlock()
		return cached, nil
	}
	coordStatesMu.Unlock()

	overlays, err := DiscoverPackOverlays(ctx)
	if err != nil {
		return nil, err
	}
	postures, err := Postures(overlays[0].Catalog)
	if err != nil {
		return nil, err
	}
	surfaces, err := CoordinatorSurfaces()
	if err != nil {
		return nil, err
	}
	folderless, err := FolderlessSurfaces()
	if err != nil {
		return nil, err
	}
	surfMap := make(map[string]surfacecatalog.Surface, len(surfaces))
	for _, s := range surfaces {
		surfMap[s.ID] = s.Surface
	}

	bindings, err := ShippedPhaseBindings()
	if err != nil {
		return nil, err
	}
	projectBindings, err := ProjectPhaseBindings()
	if err != nil {
		return nil, err
	}
	custom, err := CustomizationOverlays(ctx)
	if err != nil {
		return nil, err
	}
	seeds := buildCoordinatorSeeds(overlays, postures, surfaces)
	seeds = append(seeds, buildPhaseBindingSeeds(postures, bindings)...)
	seeds = append(seeds, buildProjectBindingSeeds(projectBindings)...)
	overlays = slices.Clone(overlays)
	for _, co := range custom {
		if !co.Coordinator {
			continue
		}
		if len(co.CoordinatorSeeds) > 0 {
			seeds = append(seeds, caseCoordinatorSeeds(len(overlays), co.CoordinatorSeeds)...)
		} else {
			seeds = append(seeds, buildCustomizationSeeds(len(overlays), surfaces, append(slices.Clone(bindings), projectBindings...))...)
		}
		overlays = append(overlays, co.Overlay)
	}
	planCache := make(map[string]toolsurface.Plan, 64)
	seen := make(map[string]bool, len(seeds))
	out := make([]CoordinatorState, 0, len(seeds))
	for _, seed := range seeds {
		st, buildErr := resolveCoordinatorSeed(seed, overlays[seed.overlayIdx], surfMap, folderless, planCache)
		if buildErr != nil {
			return nil, buildErr
		}
		if seen[st.ID] {
			continue
		}
		seen[st.ID] = true
		out = append(out, st)
	}
	coordStatesMu.Lock()
	coordStatesMemo = slices.Clone(out)
	coordStatesMu.Unlock()
	return out, nil
}

func buildCoordinatorSeeds(
	overlays []PackOverlay,
	postures []sessionprofiles.PostureSpec,
	surfaces []SurfaceInfo,
) []coordinatorSeed {
	modes := api.AllSessionModeValues()
	rootsAll := []RootTopology{
		RootsNone, RootsSingleGit, RootsSingleNonGit,
		RootsSingleExactApproval, RootsDraft,
		RootsDualGitFirst, RootsDualNonGitFirst, RootsDualNeitherGit,
		RootsDualActiveSecond, RootsDualSiblingExactApproval,
	}
	loadings := []LoadingMode{LoadingFloorOnly, LoadingPartlyLoaded, LoadingAllLoaded}

	var seeds []coordinatorSeed
	for _, mode := range modes {
		for _, p := range postures {
			for _, wf := range []WorkflowState{WorkflowAmbientIdle, WorkflowWorkersInFlight, WorkflowPendingOverlays, WorkflowInFlightAndDelivered} {
				for _, rt := range rootsAll {
					for _, ld := range loadings {
						seeds = append(seeds, coordinatorSeed{
							mode: mode, posture: p.ID, wf: wf, roots: rt, loading: ld,
							web: true, approval: gate.PostureBalanced, temp: TempScratchOnly, mcp: MCPNone,
						})
					}
				}
			}
			for _, s := range surfaces {
				for _, rt := range []RootTopology{RootsNone, RootsSingleGit, RootsDualNonGitFirst} {
					for _, ld := range loadings {
						seeds = append(seeds, coordinatorSeed{
							mode: mode, posture: p.ID, wf: WorkflowActivePhase, surfaceID: s.ID,
							roots: rt, loading: ld, web: true, approval: gate.PostureBalanced, temp: TempScratchOnly, mcp: MCPNone,
						})
					}
				}
			}
		}
	}
	seeds = append(seeds, buildOverlayAndEnvSeeds(overlays, postures, modes)...)
	// Each removed pack also meets every active phase surface.
	for ovIdx := range overlays {
		for _, s := range surfaces {
			seeds = append(seeds, coordinatorSeed{
				overlayIdx: ovIdx, mode: api.SessionModeAgent, posture: api.SessionPostureBuild, wf: WorkflowActivePhase,
				surfaceID: s.ID, roots: RootsSingleGit, loading: LoadingAllLoaded, web: true,
				approval: gate.PostureBalanced, temp: TempScratchOnly, mcp: MCPNone,
			})
		}
	}
	return seeds
}

// buildPhaseBindingSeeds adds an active phase for every shipped workflow
// binding, so bound surface templates, mode refs and advance policies render.
func buildPhaseBindingSeeds(postures []sessionprofiles.PostureSpec, bindings []PhaseBinding) []coordinatorSeed {
	var seeds []coordinatorSeed
	for i := range bindings {
		b := &bindings[i]
		for _, mode := range api.AllSessionModeValues() {
			for _, p := range postures {
				for _, rt := range []RootTopology{RootsNone, RootsSingleGit, RootsDualNonGitFirst} {
					for _, ld := range []LoadingMode{LoadingFloorOnly, LoadingAllLoaded} {
						seeds = append(seeds, coordinatorSeed{
							mode: mode, posture: p.ID, wf: WorkflowActivePhase, surfaceID: b.Resolved.CoordinatorSurface,
							roots: rt, loading: ld, web: true, approval: gate.PostureBalanced, temp: TempScratchOnly, mcp: MCPNone,
							binding: b,
						})
					}
				}
			}
		}
	}
	return seeds
}

// buildProjectBindingSeeds adds an active phase for each project workflow
// binding under both command-effect families, so a rebound mode or surface
// template meets the tools of its new surface.
func buildProjectBindingSeeds(bindings []PhaseBinding) []coordinatorSeed {
	var seeds []coordinatorSeed
	for i := range bindings {
		b := &bindings[i]
		for _, mode := range api.AllSessionModeValues() {
			for _, p := range []api.SessionPosture{api.SessionPostureBuild, api.SessionPostureSpec} {
				for _, rt := range []RootTopology{RootsNone, RootsSingleGit, RootsDualNonGitFirst} {
					for _, ld := range []LoadingMode{LoadingFloorOnly, LoadingAllLoaded} {
						seeds = append(seeds, coordinatorSeed{
							mode: mode, posture: p, wf: WorkflowActivePhase, surfaceID: b.Resolved.CoordinatorSurface,
							roots: rt, loading: ld, web: true, approval: gate.PostureBalanced, temp: TempScratchOnly, mcp: MCPNone,
							binding: b,
						})
					}
				}
				// Without web search a rootless turn cannot dispatch web research.
				seeds = append(seeds, coordinatorSeed{
					mode: mode, posture: p, wf: WorkflowActivePhase, surfaceID: b.Resolved.CoordinatorSurface,
					roots: RootsNone, loading: LoadingFloorOnly, web: false, approval: gate.PostureBalanced, temp: TempScratchOnly, mcp: MCPNone,
					binding: b,
				})
			}
		}
	}
	return seeds
}

// buildCustomizationSeeds meets a customized catalog with the ambient worker
// lifecycle, every active phase surface and every shipped and project binding.
func buildCustomizationSeeds(ovIdx int, surfaces []SurfaceInfo, phaseBindings []PhaseBinding) []coordinatorSeed {
	var seeds []coordinatorSeed
	for _, mode := range api.AllSessionModeValues() {
		for _, p := range []api.SessionPosture{api.SessionPostureBuild, api.SessionPostureOrchestrate} {
			for _, wf := range []WorkflowState{WorkflowAmbientIdle, WorkflowWorkersInFlight, WorkflowPendingOverlays, WorkflowInFlightAndDelivered} {
				for _, rt := range []RootTopology{RootsNone, RootsSingleGit} {
					seeds = append(seeds, coordinatorSeed{
						overlayIdx: ovIdx, mode: mode, posture: p, wf: wf, roots: rt, loading: LoadingAllLoaded,
						web: true, approval: gate.PostureBalanced, temp: TempScratchOnly, mcp: MCPNone,
					})
				}
			}
		}
	}
	// A closed-floor surface admits only floor loading.
	for i := range phaseBindings {
		for _, ld := range []LoadingMode{LoadingFloorOnly, LoadingAllLoaded} {
			seeds = append(seeds, coordinatorSeed{
				overlayIdx: ovIdx, mode: api.SessionModeAgent, posture: api.SessionPostureBuild, wf: WorkflowActivePhase,
				surfaceID: phaseBindings[i].Resolved.CoordinatorSurface, roots: RootsSingleGit, loading: ld,
				web: true, approval: gate.PostureBalanced, temp: TempScratchOnly, mcp: MCPNone, binding: &phaseBindings[i],
			})
		}
	}
	for _, s := range surfaces {
		for _, ld := range []LoadingMode{LoadingFloorOnly, LoadingAllLoaded} {
			seeds = append(seeds, coordinatorSeed{
				overlayIdx: ovIdx, mode: api.SessionModeAgent, posture: api.SessionPostureBuild, wf: WorkflowActivePhase,
				surfaceID: s.ID, roots: RootsSingleGit, loading: ld, web: true,
				approval: gate.PostureBalanced, temp: TempScratchOnly, mcp: MCPNone,
			})
		}
		seeds = append(seeds, coordinatorSeed{
			overlayIdx: ovIdx, mode: api.SessionModeAgent, posture: api.SessionPostureBuild, wf: WorkflowActivePhase,
			surfaceID: s.ID, roots: RootsSingleGit, loading: LoadingFloorOnly, web: false,
			approval: gate.PostureBalanced, temp: TempScratchOnly, mcp: MCPNone,
		})
	}
	return seeds
}

func caseCoordinatorSeeds(ovIdx int, in []CustomizationSeed) []coordinatorSeed {
	out := make([]coordinatorSeed, len(in))
	for i, c := range in {
		out[i] = coordinatorSeed{
			overlayIdx: ovIdx, mode: c.Mode, posture: c.Posture, wf: c.Workflow, surfaceID: c.SurfaceID,
			roots: c.Roots, loading: c.Loading, loaded: c.Loaded, web: true, vision: c.Vision,
			approval: gate.PostureBalanced, temp: TempScratchOnly, mcp: MCPNone, binding: c.Binding,
		}
	}
	return out
}

func buildOverlayAndEnvSeeds(
	overlays []PackOverlay,
	postures []sessionprofiles.PostureSpec,
	modes []api.SessionMode,
) []coordinatorSeed {
	var seeds []coordinatorSeed
	for ovIdx := range overlays {
		for _, mode := range modes {
			for _, p := range postures {
				for _, rt := range []RootTopology{RootsNone, RootsSingleGit} {
					for _, web := range []bool{false, true} {
						for _, vis := range []bool{false, true} {
							seeds = append(seeds, coordinatorSeed{
								overlayIdx: ovIdx, mode: mode, posture: p.ID, wf: WorkflowAmbientIdle,
								roots: rt, loading: LoadingAllLoaded, web: web, vision: vis,
								approval: gate.PostureBalanced, temp: TempScratchOnly, mcp: MCPNone,
							})
						}
					}
				}
				// A removed pack also narrows the worker-lifecycle surfaces.
				for _, wf := range []WorkflowState{WorkflowWorkersInFlight, WorkflowPendingOverlays, WorkflowInFlightAndDelivered} {
					for _, ld := range []LoadingMode{LoadingFloorOnly, LoadingAllLoaded} {
						seeds = append(seeds, coordinatorSeed{
							overlayIdx: ovIdx, mode: mode, posture: p.ID, wf: wf,
							roots: RootsSingleGit, loading: ld, web: true,
							approval: gate.PostureBalanced, temp: TempScratchOnly, mcp: MCPNone,
						})
					}
				}
			}
		}
	}
	allApprovals := gate.AllPostures()
	for _, mode := range modes {
		for _, p := range []api.SessionPosture{api.SessionPostureBuild, api.SessionPostureSpec} {
			for _, extH := range []bool{false, true} {
				for _, app := range allApprovals {
					for _, tmp := range []TempState{TempNone, TempScratchOnly} {
						for _, mcp := range []MCPState{MCPNone, MCPReadOnlyHint, MCPMutating} {
							seeds = append(seeds, coordinatorSeed{
								mode: mode, posture: p, wf: WorkflowAmbientIdle, roots: RootsSingleGit,
								loading: LoadingFloorOnly, web: true, extHidden: extH,
								approval: app, temp: tmp, mcp: mcp,
							})
						}
					}
				}
			}
		}
	}
	// Sweep all PythonHost domain classes across Ask/Agent and Build/Spec so
	// Runtime, Resolver, and ProjectID independently witness python_resolves_secrets.
	for _, mode := range modes {
		for _, p := range []api.SessionPosture{api.SessionPostureBuild, api.SessionPostureSpec} {
			for _, py := range AllPythonHostClasses() {
				seeds = append(seeds, coordinatorSeed{
					mode: mode, posture: p, wf: WorkflowAmbientIdle, roots: RootsSingleGit,
					loading: LoadingFloorOnly, web: true,
					approval: gate.PostureBalanced, temp: TempScratchOnly, mcp: MCPNone,
					pythonHost: py,
				})
			}
		}
	}
	return seeds
}

func resolveCoordinatorSeed(
	seed coordinatorSeed,
	overlay PackOverlay,
	surfMap map[string]surfacecatalog.Surface,
	folderless []string,
	planCache map[string]toolsurface.Plan,
) (CoordinatorState, error) {
	roots, activeRootID, hasGit, anyGit, err := buildRootsForTopology(seed.roots)
	if err != nil {
		return CoordinatorState{}, err
	}
	scratch := buildTempPath(seed.temp)
	allowlist := slices.Clone(overlay.SpawnAllowlist)
	// A bound run's roster is the one its manifest declares (SessionPolicy.RosterFor).
	if seed.binding != nil && len(seed.binding.AllowedAgents) > 0 {
		allowlist = slices.Clone(seed.binding.AllowedAgents)
	}
	if !seed.web {
		webAgents := map[string]bool{}
		for _, w := range overlay.WorkerAgents {
			if w.ToolProfile == "web_research" {
				webAgents[w.ID] = true
			}
		}
		allowlist = slices.DeleteFunc(allowlist, func(id string) bool { return webAgents[id] })
	}
	if seed.mode == api.SessionModeAsk {
		allowlist = prompts.ReadOnlyAgents(allowlist)
	}

	sess := &api.Session{Mode: seed.mode, Posture: seed.posture, WorkspaceRootID: activeRootID}
	if activePath := activeRootPath(roots, activeRootID); activePath != "" {
		sess.WorkspacePath = activePath
	}
	runCtx, implState := coordinatorRunInputs(seed, allowlist)
	history := []api.Message{{Role: api.MessageRoleUser, Content: "Inspect current state"}}
	tp := surface.ResolveTurnProfile(runCtx, sess, history, implState)

	excludedReason := coordinatorExclusionReason(seed, overlay, tp, surfMap, folderless)
	planKey := fmt.Sprintf("%s|%s|%t|%s|%s|%d", tp.SurfaceID, tp.SessionMode, tp.WorkflowActive, tp.PhaseCoordinatorSurface, tp.AdvanceWhenGateMet, len(roots))
	plan, cached := planCache[planKey]
	if !cached {
		var err error
		plan, err = surface.CompileToolPlan(tp, len(roots))
		if err != nil {
			return CoordinatorState{}, err
		}
		planCache[planKey] = plan
	}
	var loaded map[string]bool
	var loadExclude string
	if len(seed.loaded) > 0 {
		loaded = make(map[string]bool, len(seed.loaded))
		deferred := plan.DeferredNames()
		for _, name := range seed.loaded {
			if !slices.Contains(deferred, name) {
				return CoordinatorState{}, fmt.Errorf("seed loaded tool %q is not deferred on surface %s", name, tp.SurfaceID)
			}
			loaded[name] = true
		}
	} else {
		loaded, loadExclude = selectLoadedTools(plan, seed.loading)
	}
	if excludedReason == "" && loadExclude != "" {
		excludedReason = loadExclude
	}

	id := fmt.Sprintf(
		"coord/%s/mode=%s/posture=%s/wf=%s/req=%s/surf=%s/roots=%s/load=%s/web=%t/vis=%t/extH=%t/app=%s/temp=%s/mcp=%s",
		overlay.ID, seed.mode, seed.posture, seed.wf, seed.surfaceID, tp.SurfaceID,
		seed.roots, seed.loading, seed.web, seed.vision, seed.extHidden, seed.approval, seed.temp, seed.mcp,
	)
	if len(seed.loaded) > 0 {
		id += "/loaded=" + strings.Join(seed.loaded, "+")
	}
	if seed.binding != nil {
		id += "/bind=" + seed.binding.WorkflowID + ":" + seed.binding.PhaseID
	}
	pyHost, pyClass := PythonHostForClass(seed.pythonHost, len(roots))
	if seed.pythonHost != "" {
		id += "/py=" + string(pyClass)
	}
	narrowed, err := NarrowProfilesForPosture(overlay.Profiles, seed.posture, false)
	if err != nil {
		return CoordinatorState{}, err
	}
	cmdEffects, err := surfacecatalog.AdmittedCommandEffects(sandbox.ProfilesFor(narrowed, len(roots) > 0), prompts.CoordinatorProfileID, tp.SurfaceID)
	if err != nil {
		return CoordinatorState{}, err
	}
	flowTable, err := surface.ShippedCoordinatorFlowTable()
	if err != nil {
		return CoordinatorState{}, err
	}
	directWorkReturns := surface.DirectWorkReturns(flowTable, runCtx, history, implState, sess)

	return CoordinatorState{
		ID: id, PackOverlayID: overlay.ID, SessionMode: seed.mode, Posture: seed.posture,
		PythonHost:      pyHost,
		PythonHostClass: pyClass,
		WorkflowState:   seed.wf, RequestedSurfaceID: seed.surfaceID, RootTopology: seed.roots,
		Loading: seed.loading, WebSearch: seed.web, Vision: seed.vision,
		CommandExternalHidden: seed.extHidden, ApprovalPosture: seed.approval,
		TempState: seed.temp, MCPState: seed.mcp, Roots: roots, ActiveRootID: activeRootID, RootCount: len(roots), ProjectChat: len(roots) > 0,
		HasGit: hasGit, HasAnyGitRoot: anyGit, SessionScratchDir: scratch,
		SpawnAllowlist: allowlist,
		RunContext:     runCtx, PhaseBinding: seed.binding, ImplementState: implState, History: history,
		TurnProfile: tp, Plan: plan, CommandEffects: cmdEffects, DirectWorkReturns: directWorkReturns,
		Loaded: loaded, Overlay: overlay,
		Excluded: excludedReason != "", ExcludedReason: excludedReason,
	}, nil
}

func coordinatorRunInputs(seed coordinatorSeed, allowlist []string) (api.CoordinatorRunContext, surface.ImplementSessionState) {
	runCtx := api.CoordinatorRunContext{AllowedAgents: allowlist}
	var st surface.ImplementSessionState
	switch seed.wf {
	case WorkflowAmbientIdle:
	case WorkflowWorkersInFlight:
		st.WorkersInFlight = 2
	case WorkflowPendingOverlays:
		st.PendingOverlayIDs = []string{"overlay-1"}
		st.WorkersDelivered = 1
	case WorkflowInFlightAndDelivered:
		st.WorkersInFlight = 1
		st.WorkersDelivered = 1
		st.PendingOverlayIDs = []string{"overlay-1"}
	case WorkflowActivePhase:
		runCtx.RunID = "run-phase-1"
		runCtx.WorkflowID = "fixture-workflow"
		runCtx.PhaseCoordinatorSurface = seed.surfaceID
		if seed.surfaceID == "await_host" {
			runCtx.PhaseHostHeld = true
		}
		if seed.surfaceID == "workflow_compose" {
			runCtx.HasComposeDraft = true
		}
		if seed.binding != nil {
			applyPhaseBinding(&runCtx, *seed.binding)
		}
	}
	return runCtx, st
}

// RunStateVariants returns st under each active run state, its turn profile
// re-resolved by the production selector. Run-state fields do not enter tool
// projection, so the variants share st's authority.
func RunStateVariants(st CoordinatorState) ([]CoordinatorState, error) {
	if strings.TrimSpace(st.RunContext.RunID) == "" {
		return nil, nil
	}
	sess := &api.Session{Mode: st.SessionMode, Posture: st.Posture, WorkspaceRootID: st.ActiveRootID}
	if activePath := activeRootPath(st.Roots, st.ActiveRootID); activePath != "" {
		sess.WorkspacePath = activePath
	}
	contexts := ActiveRunStateContexts(st.RunContext)
	out := make([]CoordinatorState, 0, len(contexts))
	for _, runCtx := range contexts {
		v := st
		v.RunContext = runCtx
		v.TurnProfile = surface.ResolveTurnProfile(runCtx, sess, st.History, st.ImplementState)
		if v.TurnProfile.SurfaceID != st.TurnProfile.SurfaceID {
			return nil, fmt.Errorf("%s: run state %q resolved surface %q, want %q", st.ID,
				surface.ResolveRunStateOverlay(runCtx), v.TurnProfile.SurfaceID, st.TurnProfile.SurfaceID)
		}
		v.ID = st.ID + "/run=" + string(surface.ResolveRunStateOverlay(runCtx))
		out = append(out, v)
	}
	return out, nil
}

// WorkerProgressVariants returns st under each progress of its workers for which
// the production selector keeps st's surface.
func WorkerProgressVariants(st CoordinatorState) ([]CoordinatorState, error) {
	table, err := surface.ShippedCoordinatorFlowTable()
	if err != nil {
		return nil, err
	}
	sess := &api.Session{Mode: st.SessionMode, Posture: st.Posture, WorkspaceRootID: st.ActiveRootID}
	if activePath := activeRootPath(st.Roots, st.ActiveRootID); activePath != "" {
		sess.WorkspacePath = activePath
	}
	var out []CoordinatorState
	for _, progress := range []WorkflowState{WorkflowAmbientIdle, WorkflowWorkersInFlight, WorkflowPendingOverlays, WorkflowInFlightAndDelivered} {
		v := st
		_, v.ImplementState = coordinatorRunInputs(coordinatorSeed{wf: progress}, nil)
		v.TurnProfile = surface.ResolveTurnProfile(v.RunContext, sess, v.History, v.ImplementState)
		if v.TurnProfile.SurfaceID != st.TurnProfile.SurfaceID {
			continue
		}
		v.DirectWorkReturns = surface.DirectWorkReturns(table, v.RunContext, v.History, v.ImplementState, sess)
		v.ID = st.ID + "/workers=" + string(progress)
		out = append(out, v)
	}
	return out, nil
}

func surfaceTemplatesLoadedInCatalog(overlay PackOverlay, tp surface.TurnProfile) bool {
	if overlay.Catalog == nil {
		return true
	}
	if tp.SurfaceTemplate != "" {
		if _, _, ok := prompts.ResolveCatalogTemplateUnit(overlay.Catalog, tp.SurfaceTemplate); !ok {
			return false
		}
	}
	for _, modeRef := range tp.ModeRefs {
		if _, _, ok := prompts.ResolveCatalogTemplateUnit(overlay.Catalog, surface.ModeTemplateRef(modeRef)); !ok {
			return false
		}
	}
	return true
}

func coordinatorExclusionReason(
	seed coordinatorSeed,
	overlay PackOverlay,
	tp surface.TurnProfile,
	surfMap map[string]surfacecatalog.Surface,
	folderless []string,
) string {
	if !surfaceTemplatesLoadedInCatalog(overlay, tp) {
		return "surface_template_pack_removed_in_overlay"
	}
	if seed.wf == WorkflowActivePhase && seed.surfaceID != "" {
		reqRow := surfMap[seed.surfaceID]
		if seed.mode == api.SessionModeAsk && reqRow.RequiresAgent {
			return "requires_agent_surface_rejected_in_ask_mode"
		}
		// internal/workflow/phases/ask_mode.go:checkAskPhase refuses entering it.
		if seed.mode == api.SessionModeAsk && seed.binding != nil && seed.binding.RequiresAgent {
			return "requires_agent_phase_rejected_in_ask_mode"
		}
		if seed.roots == RootsNone && !slices.Contains(folderless, seed.surfaceID) {
			return "workflow_phase_surface_requires_project_root"
		}
	}
	hasPendingOverlay := seed.wf == WorkflowPendingOverlays || seed.wf == WorkflowInFlightAndDelivered
	if hasPendingOverlay && seed.roots == RootsNone {
		return "pending_overlays_require_project_root"
	}
	if hasPendingOverlay && seed.mode == api.SessionModeAsk {
		return "pending_overlays_require_agent_mode"
	}
	if seed.roots == RootsNone && tp.SurfaceID != "implement_park" && !slices.Contains(folderless, tp.SurfaceID) {
		return "resolved_surface_requires_project_root"
	}
	return ""
}
