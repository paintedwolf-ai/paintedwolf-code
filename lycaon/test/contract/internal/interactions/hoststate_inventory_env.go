package interactions

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func (inv *HostStateInventory) loadingAndAgentRows(ctx context.Context) []DomainClassRow {
	d := inv.in.Domains
	var rows []DomainClassRow
	partly := func(obs stateObservation) bool { return len(obs.Activated) > 0 && len(obs.Remaining) > 0 }
	for _, ld := range d.LoadingModes {
		c := row("deferred_tool_loading", "internal/coordinator/promptloop:compileRuntimeToolPlan", string(ld), RecipientCoordinator)
		c.FuzzSelectable = coordinatorResolvesTo(d, func(s *hoststate.CoordinatorSeed) { s.Loading = ld }, func(st hoststate.CoordinatorState) bool { return st.Loading == ld })
		if st, obs, ok := inv.coordWitness(func(st hoststate.CoordinatorState, obs stateObservation) bool {
			return st.Loading == ld && (ld != hoststate.LoadingPartlyLoaded || partly(obs))
		}); ok {
			c = c.witness(st.ID, string(ld), fmt.Sprintf("activated=%v remaining=%v", obs.Activated, obs.Remaining))
		}
		rows = append(rows, c)
	}
	for _, ld := range d.WorkerLoadings {
		w := row("deferred_tool_loading", "internal/coordinator/promptloop/worker_tool_plan.go:compileWorkerToolPlan", string(ld), RecipientWorker)
		w.FuzzSelectable = workerResolvesTo(ctx, d, func(s *hoststate.WorkerSeed) { s.Loading = ld }, func(ws hoststate.WorkerState) bool { return ws.Loading == ld })
		if ws, obs, ok := inv.workerWitness(func(ws hoststate.WorkerState, obs stateObservation) bool {
			return ws.Loading == ld && (ld != hoststate.WorkerLoadingPartlyLoaded || partly(obs))
		}); ok {
			w = w.witness(ws.ID, string(ld), fmt.Sprintf("activated=%v remaining=%v", obs.Activated, obs.Remaining))
		}
		rows = append(rows, w)
	}
	if len(d.Overlays) == 0 {
		return rows
	}
	for _, ag := range d.Overlays[0].WorkerAgents {
		a := row("worker_agent_profile", "internal/agentdef:LoadEffectiveWithCatalog", ag.ID+":"+ag.ToolProfile, RecipientWorker)
		a.FuzzSelectable = workerResolvesTo(ctx, d, func(s *hoststate.WorkerSeed) { s.AgentID = ag.ID }, func(ws hoststate.WorkerState) bool { return ws.AgentID == ag.ID })
		if ws, _, ok := inv.workerWitness(func(ws hoststate.WorkerState, _ stateObservation) bool { return ws.AgentID == ag.ID }); ok {
			a = a.witness(ws.ID, ag.ID, "profile="+ws.ToolProfile)
		}
		rows = append(rows, a)
	}
	return rows
}

// envToggle is one Boolean host input with its seed setters and the delivered
// observation that carries it.
type envToggle struct {
	domain, source string
	coord          func(*hoststate.CoordinatorSeed, bool)
	worker         func(*hoststate.WorkerSeed, bool)
	coordState     func(hoststate.CoordinatorState) bool
	workerState    func(hoststate.WorkerState) bool
	delivered      func(stateObservation) bool
}

var envToggles = []envToggle{
	{
		domain: "web_search", source: "internal/coordinator/promptloop:webSearchEnabled",
		coord:       func(s *hoststate.CoordinatorSeed, b bool) { s.WebSearch = b },
		worker:      func(s *hoststate.WorkerSeed, b bool) { s.WebSearch = b },
		coordState:  func(st hoststate.CoordinatorState) bool { return st.WebSearch },
		workerState: func(ws hoststate.WorkerState) bool { return ws.WebSearch },
		delivered:   func(o stateObservation) bool { return o.WebSearch },
	},
	{
		domain: "vision", source: "internal/prompts:Reader.WithVision",
		coord:       func(s *hoststate.CoordinatorSeed, b bool) { s.Vision = b },
		worker:      func(s *hoststate.WorkerSeed, b bool) { s.Vision = b },
		coordState:  func(st hoststate.CoordinatorState) bool { return st.Vision },
		workerState: func(ws hoststate.WorkerState) bool { return ws.Vision },
		delivered:   func(o stateObservation) bool { return o.Vision },
	},
	{
		domain: "command_external_hidden", source: "internal/session/profiles:CommandExternalHidden",
		coord:       func(s *hoststate.CoordinatorSeed, b bool) { s.CommandExternalHidden = b },
		worker:      func(s *hoststate.WorkerSeed, b bool) { s.CommandExternalHidden = b },
		coordState:  func(st hoststate.CoordinatorState) bool { return st.CommandExternalHidden },
		workerState: func(ws hoststate.WorkerState) bool { return ws.CommandExternalHidden },
		delivered:   func(o stateObservation) bool { return o.ExternalHidden },
	},
}

func (inv *HostStateInventory) envToggleRows(ctx context.Context) []DomainClassRow {
	d := inv.in.Domains
	var rows []DomainClassRow
	for _, tg := range envToggles {
		for _, b := range []bool{false, true} {
			val := fmt.Sprintf("%t", b)
			c := row(tg.domain, tg.source, val, RecipientCoordinator)
			c.FuzzSelectable = coordinatorResolvesTo(d, func(s *hoststate.CoordinatorSeed) { tg.coord(s, b) }, func(st hoststate.CoordinatorState) bool { return tg.coordState(st) == b })
			if st, _, ok := inv.coordWitness(func(st hoststate.CoordinatorState, obs stateObservation) bool {
				return tg.coordState(st) == b && tg.delivered(obs) == b
			}); ok {
				c = c.witness(st.ID, val, "reader="+val)
			}
			w := row(tg.domain, tg.source, val, RecipientWorker)
			w.FuzzSelectable = workerResolvesTo(ctx, d, func(s *hoststate.WorkerSeed) { tg.worker(s, b) }, func(ws hoststate.WorkerState) bool { return tg.workerState(ws) == b })
			if ws, _, ok := inv.workerWitness(func(ws hoststate.WorkerState, obs stateObservation) bool {
				return tg.workerState(ws) == b && tg.delivered(obs) == b
			}); ok {
				w = w.witness(ws.ID, val, "agent="+ws.AgentID+" reader="+val)
			}
			rows = append(rows, c, w)
		}
	}
	for _, held := range []bool{false, true} {
		val := fmt.Sprintf("%t", held)
		w := row("held_review", "internal/session/workerworkspace:RecordTopology", val, RecipientWorker)
		w.FuzzSelectable = workerResolvesTo(ctx, d, func(s *hoststate.WorkerSeed) { s.HoldsReview = held }, func(ws hoststate.WorkerState) bool { return ws.HoldsReview == held })
		if ws, _, ok := inv.workerWitness(func(ws hoststate.WorkerState, obs stateObservation) bool {
			return ws.HoldsReview == held && obs.QueriesReviews == held
		}); ok {
			w = w.witness(ws.ID, val, "reader="+val)
		}
		rows = append(rows, w)
	}
	for _, tmp := range d.TempStates {
		c := row("temp_roots", "internal/session/profiles:Machine", string(tmp), RecipientCoordinator)
		c.FuzzSelectable = coordinatorResolvesTo(d, func(s *hoststate.CoordinatorSeed) { s.TempState = tmp }, func(st hoststate.CoordinatorState) bool { return st.TempState == tmp })
		if st, _, ok := inv.coordWitness(func(st hoststate.CoordinatorState, _ stateObservation) bool { return st.TempState == tmp }); ok {
			c = c.witness(st.ID, string(tmp), fmt.Sprintf("scratch=%t", st.SessionScratchDir != ""))
		}
		rows = append(rows, c)
	}
	for _, tmp := range d.TempStates {
		w := row("temp_roots", "internal/session/profiles:Machine", string(tmp), RecipientWorker)
		w.FuzzSelectable = workerResolvesTo(ctx, d, func(s *hoststate.WorkerSeed) { s.TempState = tmp }, func(ws hoststate.WorkerState) bool { return ws.TempState == tmp })
		if ws, _, ok := inv.workerWitness(func(ws hoststate.WorkerState, _ stateObservation) bool { return ws.TempState == tmp }); ok {
			w = w.witness(ws.ID, string(tmp), fmt.Sprintf("scratch=%t", ws.SessionScratchDir != ""))
		}
		rows = append(rows, w)
	}
	mcpObserved := func(mcp hoststate.MCPState, obs stateObservation) bool {
		switch mcp {
		case hoststate.MCPNone:
			return !obs.MCPAttached
		case hoststate.MCPReadOnlyHint:
			return obs.MCPAttached && obs.MCPReadOnly
		case hoststate.MCPMutating:
			return obs.MCPAttached && !obs.MCPReadOnly
		default:
			return false
		}
	}
	workerAdmitsMCP := false
	if len(d.Overlays) > 0 {
		byProfile := make(map[string]bool, len(d.Overlays[0].Profiles))
		for _, p := range d.Overlays[0].Profiles {
			byProfile[p.ID] = p.ToolAllowed("mcp_fixture_inspect")
		}
		for _, ag := range d.Overlays[0].WorkerAgents {
			if byProfile[ag.ToolProfile] {
				workerAdmitsMCP = true
				break
			}
		}
	}
	for _, mcp := range hoststate.AllMCPStates() {
		c := row("mcp_attachment", "internal/tools:PlanMCPTools", string(mcp), RecipientCoordinator)
		c.FuzzSelectable = coordinatorResolvesTo(d, func(s *hoststate.CoordinatorSeed) { s.MCPState = mcp }, func(st hoststate.CoordinatorState) bool { return st.MCPState == mcp })
		if st, obs, ok := inv.coordWitness(func(st hoststate.CoordinatorState, obs stateObservation) bool {
			return st.MCPState == mcp && mcpObserved(mcp, obs)
		}); ok {
			c = c.witness(st.ID, string(mcp), fmt.Sprintf("mcp_attached=%t readonly=%t", obs.MCPAttached, obs.MCPReadOnly))
		}
		w := row("mcp_attachment", "internal/coordinator/promptloop/worker_tool_plan.go:resolveMCPMetas", string(mcp), RecipientWorker)
		w.FuzzSelectable = workerResolvesTo(ctx, d, func(s *hoststate.WorkerSeed) { s.MCPState = mcp }, func(ws hoststate.WorkerState) bool { return ws.MCPState == mcp })
		if ws, obs, ok := inv.workerWitness(func(ws hoststate.WorkerState, obs stateObservation) bool {
			if ws.MCPState != mcp {
				return false
			}
			if workerAdmitsMCP {
				return mcpObserved(mcp, obs)
			}
			// No stock worker profile admits mcp_* (sandbox.ToolProfile.ToolAllowed
			// is deny-by-default), so verify MCP tools are withheld from workers.
			return !obs.MCPAttached
		}); ok {
			res := fmt.Sprintf("agent=%s mcp_attached=%t readonly=%t", ws.AgentID, obs.MCPAttached, obs.MCPReadOnly)
			if !workerAdmitsMCP && mcp != hoststate.MCPNone {
				res += " (withheld_by_worker_profile)"
			}
			w = w.witness(ws.ID, string(mcp), res)
		}
		rows = append(rows, c, w)
	}
	for _, py := range hoststate.AllPythonHostClasses() {
		c := row("python_host", "internal/toolcontract/secret_surface.go:PythonSession.RequestAuthority", string(py), RecipientCoordinator)
		c.FuzzSelectable = coordinatorResolvesTo(d, func(s *hoststate.CoordinatorSeed) { s.PythonHostClass = py }, func(st hoststate.CoordinatorState) bool { return st.PythonHostClass == py })
		if st, obs, ok := inv.coordWitness(func(st hoststate.CoordinatorState, obs stateObservation) bool {
			if st.PythonHostClass != py {
				return false
			}
			if py == hoststate.PythonHostInstalledProject {
				return obs.PythonResolvesSecrets
			}
			return !obs.PythonResolvesSecrets
		}); ok {
			c = c.witness(st.ID, string(py), fmt.Sprintf("runtime=%t resolver=%t project=%t python_resolves_secrets=%t",
				st.PythonHost.Services.Runtime, st.PythonHost.Services.Resolver, st.PythonHost.ProjectID != "", obs.PythonResolvesSecrets))
		}
		w := row("python_host", "internal/toolcontract/secret_surface.go:PythonSession.RequestAuthority", string(py), RecipientWorker)
		w.FuzzSelectable = workerResolvesTo(ctx, d, func(s *hoststate.WorkerSeed) { s.PythonHostClass = py }, func(ws hoststate.WorkerState) bool { return ws.PythonHostClass == py })
		if ws, obs, ok := inv.workerWitness(func(ws hoststate.WorkerState, obs stateObservation) bool {
			if ws.PythonHostClass != py {
				return false
			}
			if py == hoststate.PythonHostInstalledProject {
				return obs.PythonResolvesSecrets
			}
			return !obs.PythonResolvesSecrets
		}); ok {
			w = w.witness(ws.ID, string(py), fmt.Sprintf("agent=%s branch=%s runtime=%t resolver=%t project=%t python_resolves_secrets=%t",
				ws.AgentID, ws.BranchView, ws.PythonHost.Services.Runtime, ws.PythonHost.Services.Resolver, ws.PythonHost.ProjectID != "", obs.PythonResolvesSecrets))
		}
		rows = append(rows, c, w)
	}
	for _, b := range []bool{false, true} {
		val := fmt.Sprintf("python_resolves_secrets=%t", b)
		c := row("managed_secret_authority", "internal/prompts/reader_facts.go:PythonResolvesSecrets", val, RecipientCoordinator)
		c.FuzzSelectable = coordinatorResolvesTo(d, func(s *hoststate.CoordinatorSeed) {
			if b {
				s.SessionMode = api.SessionModeAgent
				s.Posture = api.SessionPostureBuild
				s.PythonHostClass = hoststate.PythonHostInstalledProject
			} else {
				s.PythonHostClass = hoststate.PythonHostNoResolver
			}
		}, func(st hoststate.CoordinatorState) bool {
			return (st.PythonHostClass == hoststate.PythonHostInstalledProject && st.SessionMode == api.SessionModeAgent) == b
		})
		if st, obs, ok := inv.coordWitness(func(_ hoststate.CoordinatorState, obs stateObservation) bool {
			return obs.PythonResolvesSecrets == b
		}); ok {
			c = c.witness(st.ID, val, fmt.Sprintf("python_resolves_secrets=%t secret_process_env_admitted=%t", obs.PythonResolvesSecrets, obs.SecretProcessEnvAdmitted))
		}
		w := row("managed_secret_authority", "internal/prompts/reader_facts.go:PythonResolvesSecrets", val, RecipientWorker)
		w.FuzzSelectable = workerResolvesTo(ctx, d, func(s *hoststate.WorkerSeed) {
			if b {
				s.AgentID = "implementer"
				s.ParentSessionMode = api.SessionModeAgent
				s.Posture = api.SessionPostureBuild
				s.BranchView = hoststate.BranchIsolatedWorker
				s.PythonHostClass = hoststate.PythonHostInstalledProject
			} else {
				s.PythonHostClass = hoststate.PythonHostNoResolver
			}
		}, func(ws hoststate.WorkerState) bool {
			return (ws.PythonHostClass == hoststate.PythonHostInstalledProject && ws.OnWorkerBranch && ws.MutationCapable && ws.ParentSessionMode == api.SessionModeAgent) == b
		})
		if ws, obs, ok := inv.workerWitness(func(_ hoststate.WorkerState, obs stateObservation) bool {
			return obs.PythonResolvesSecrets == b
		}); ok {
			w = w.witness(ws.ID, val, fmt.Sprintf("agent=%s branch=%s python_resolves_secrets=%t secret_process_env_admitted=%t",
				ws.AgentID, ws.BranchView, obs.PythonResolvesSecrets, obs.SecretProcessEnvAdmitted))
		}
		rows = append(rows, c, w)

		envVal := fmt.Sprintf("secret_process_env_admitted=%t", b)
		ce := row("managed_secret_authority", "internal/prompts/reader_facts.go:SecretProcessEnvAdmitted", envVal, RecipientCoordinator)
		ce.FuzzSelectable = coordinatorResolvesTo(d, func(s *hoststate.CoordinatorSeed) {
			if b {
				s.SessionMode = api.SessionModeAgent
				s.Posture = api.SessionPostureBuild
			} else {
				s.SessionMode = api.SessionModeAsk
			}
		}, func(st hoststate.CoordinatorState) bool {
			return (st.SessionMode == api.SessionModeAgent) == b
		})
		if st, obs, ok := inv.coordWitness(func(_ hoststate.CoordinatorState, obs stateObservation) bool {
			return obs.SecretProcessEnvAdmitted == b
		}); ok {
			ce = ce.witness(st.ID, envVal, fmt.Sprintf("secret_process_env_admitted=%t can_name_secret_variable=%t", obs.SecretProcessEnvAdmitted, obs.CanNameSecretVariable))
		}
		we := row("managed_secret_authority", "internal/prompts/reader_facts.go:SecretProcessEnvAdmitted", envVal, RecipientWorker)
		we.FuzzSelectable = workerResolvesTo(ctx, d, func(s *hoststate.WorkerSeed) {
			if b {
				s.AgentID = "implementer"
				s.ParentSessionMode = api.SessionModeAgent
				s.Posture = api.SessionPostureBuild
			} else {
				s.AgentID = "repo-researcher"
				s.ParentSessionMode = api.SessionModeAsk
				s.Posture = api.SessionPostureSpec
			}
		}, func(ws hoststate.WorkerState) bool {
			return (ws.MutationCapable && ws.ParentSessionMode == api.SessionModeAgent) == b
		})
		if ws, obs, ok := inv.workerWitness(func(_ hoststate.WorkerState, obs stateObservation) bool {
			return obs.SecretProcessEnvAdmitted == b
		}); ok {
			we = we.witness(ws.ID, envVal, fmt.Sprintf("agent=%s secret_process_env_admitted=%t can_name_secret_variable=%t",
				ws.AgentID, obs.SecretProcessEnvAdmitted, obs.CanNameSecretVariable))
		}
		rows = append(rows, ce, we)
	}
	return rows
}

// Fuzz bases: each varies one coordinate from a seed production admits.
func coordinatorBases(d *hoststate.SeedDomains) []hoststate.CoordinatorSeed {
	var out []hoststate.CoordinatorSeed
	for _, wf := range []hoststate.WorkflowState{hoststate.WorkflowAmbientIdle, hoststate.WorkflowActivePhase} {
		for _, p := range d.Postures {
			for _, ld := range []hoststate.LoadingMode{hoststate.LoadingFloorOnly, hoststate.LoadingAllLoaded} {
				for _, s := range d.Surfaces {
					out = append(out, hoststate.CoordinatorSeed{
						SessionMode: api.SessionModeAgent, Posture: p.ID, WorkflowState: wf, SurfaceID: s.ID,
						RootTopology: hoststate.RootsSingleGit, Loading: ld, WebSearch: true,
						ApprovalPosture: gate.PostureBalanced, TempState: hoststate.TempScratchOnly, MCPState: hoststate.MCPNone,
						PythonHostClass: hoststate.PythonHostInstalledProject,
					})
					if wf == hoststate.WorkflowAmbientIdle {
						break
					}
				}
			}
		}
	}
	return out
}

func workerBases(d *hoststate.SeedDomains, overlay int) []hoststate.WorkerSeed {
	var out []hoststate.WorkerSeed
	if overlay >= len(d.Overlays) {
		return nil
	}
	for _, ag := range d.Overlays[overlay].WorkerAgents {
		for _, ld := range []hoststate.WorkerLoadingMode{hoststate.WorkerLoadingStickyOnly, hoststate.WorkerLoadingAllLoaded} {
			out = append(out, hoststate.WorkerSeed{
				OverlayIndex: overlay, AgentID: ag.ID, Posture: api.SessionPostureBuild, BranchView: hoststate.BranchMainGit,
				RootCount: 1, Loading: ld, ParentSessionMode: api.SessionModeAgent, WebSearch: true, ApprovalPosture: gate.PostureBalanced,
				TempState: hoststate.TempNone, MCPState: hoststate.MCPNone, PythonHostClass: hoststate.PythonHostInstalledProject,
			})
		}
	}
	return out
}

// coordinatorResolvesTo reports whether a mutated coordinator seed survives the
// fuzz codec round trip and resolves to an admitted state accept takes.
func coordinatorResolvesTo(d *hoststate.SeedDomains, mutate func(*hoststate.CoordinatorSeed), accept func(hoststate.CoordinatorState) bool) bool {
	for _, seed := range coordinatorBases(d) {
		mutate(&seed)
		raw, err := d.EncodeCoordinator(seed, hoststate.SeedTail{})
		if err != nil {
			continue
		}
		decoded, err := d.Decode(raw)
		if err != nil || decoded.Worker || decoded.Coordinator != seed {
			continue
		}
		st, err := hoststate.ResolveCoordinatorSeed(d, decoded.Coordinator)
		if err == nil && !st.Excluded && accept(st) {
			return true
		}
	}
	return false
}

// workerResolvesTo is coordinatorResolvesTo for worker seeds, starting from
// every agent of the overlay a mutation selects.
func workerResolvesTo(ctx context.Context, d *hoststate.SeedDomains, mutate func(*hoststate.WorkerSeed), accept func(hoststate.WorkerState) bool) bool {
	probe := hoststate.WorkerSeed{}
	mutate(&probe)
	for _, seed := range workerBases(d, probe.OverlayIndex) {
		mutate(&seed)
		raw, err := d.EncodeWorker(seed, hoststate.SeedTail{})
		if err != nil {
			continue
		}
		decoded, err := d.Decode(raw)
		if err != nil || !decoded.Worker || !decoded.WorkerRoute || decoded.WorkerSeed != seed {
			continue
		}
		ws, err := hoststate.ResolveWorkerSeed(ctx, d, decoded.WorkerSeed)
		if err == nil && !ws.Excluded && accept(ws) {
			return true
		}
	}
	return false
}
