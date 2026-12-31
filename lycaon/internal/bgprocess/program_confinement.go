package bgprocess

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/confine"
)

// ProgramStage is the place and confinement of one external process a program
// job launched.
type ProgramStage struct {
	Folder   Folder
	Boundary confine.Boundary
	Report   confine.Report
	Lease    StageLease
}

// StageLease is what a program job reads from a running stage's action lease.
type StageLease interface {
	Refusals() confine.SandboxRefusals
	OnRefusal(func())
	LineageID() string
	ObservedHosts() []confine.EgressHost
	HostsOmitted() int
}

// ProgramHistory is the confinement a program gathered before its job
// existed: the first applied boundary and the stages that already settled.
type ProgramHistory struct {
	Boundary confine.Boundary
	Report   confine.Report
	Settled  confine.SandboxRefusals
	Network  []confine.EgressHost
	// NetworkOmitted counts connections that Network does not name.
	NetworkOmitted int
	GitTransports  []confine.GitTransportObservation
	RefusalsShown  int
}

// Settle records one stage that settled before the job existed.
func (h *ProgramHistory) Settle(stage ProgramStage, refusals confine.SandboxRefusals, network []confine.EgressHost, transports ...confine.GitTransportObservation) {
	if !h.Boundary.Applied && stage.Boundary.Applied {
		h.Boundary, h.Report = stage.Boundary, stage.Report
	}
	h.Settled = h.Settled.Merge(refusals)
	h.Network = append(h.Network, network...)
	if stage.Lease != nil {
		h.NetworkOmitted += stage.Lease.HostsOmitted()
	}
	for _, transport := range transports {
		h.GitTransports = append(h.GitTransports, transport.Clone())
	}
}

// seed starts a program job from its history. The promoting call's result
// already showed the settled refusals.
func (proc *Process) seed(history ProgramHistory) {
	proc.boundary, proc.facts.Report = history.Boundary, history.Report
	proc.program.settled = history.Settled
	proc.program.network = append([]confine.EgressHost(nil), history.Network...)
	proc.program.networkOmitted = history.NetworkOmitted
	for _, transport := range history.GitTransports {
		proc.program.transports = append(proc.program.transports, transport.Clone())
	}
	proc.refusals.advance(history.RefusalsShown)
}

// programStages gathers a program job's stage confinement: live leases while
// their processes run, then each stage's settled reports.
type programStages struct {
	live []StageLease
	// places holds where each running stage works.
	places []*Folder
	// lineages names every stage's launch, which can outlive the stage.
	lineages       []string
	settled        confine.SandboxRefusals
	network        []confine.EgressHost
	networkOmitted int
	transports     []confine.GitTransportObservation
}

// endLocked closes the account of a program whose job is over. What a stage
// that did not settle still reports has nowhere to go, so its last refusals are
// lost.
func (p *programStages) endLocked() {
	for _, lease := range p.live {
		p.settled = p.settled.Merge(lease.Refusals()).Losing(confine.WitnessIncomplete)
		p.network = append(p.network, lease.ObservedHosts()...)
		p.networkOmitted += lease.HostsOmitted()
	}
	p.live, p.places = nil, nil
}

// JobConfinement is a job's confinement facts captured at one moment. A pipeline
// job reads its own spawn; a program job reads the stages it launched.
type JobConfinement struct {
	Boundary confine.Boundary
	Report   confine.Report
	spawn    confine.SpawnFacts
	stages   *programStages
	settled  *confine.Observation
}

// SpawnConfinement is the confinement of a job that spawned its own processes.
func SpawnConfinement(boundary confine.Boundary, facts confine.SpawnFacts) JobConfinement {
	return JobConfinement{Boundary: boundary, Report: facts.Report, spawn: facts}
}

// Refusals is what the kernel has refused the job so far.
func (c JobConfinement) Refusals() confine.SandboxRefusals {
	if c.stages == nil {
		return c.spawn.Refusals()
	}
	return c.stages.settled
}

// SettledRefusals waits for an ended pipeline's last reports; program stages
// settle before their job ends.
func (c JobConfinement) SettledRefusals(ctx context.Context) confine.SandboxRefusals {
	if c.stages == nil {
		return c.spawn.SettledRefusals(ctx)
	}
	return c.Refusals()
}

// Network is every mediated destination the job's processes reached.
func (c JobConfinement) Network() []confine.EgressHost {
	if c.stages == nil {
		return c.spawn.MediatedNetwork()
	}
	return append([]confine.EgressHost(nil), c.stages.network...)
}

// destinationsLocked is every destination the job has reached, also by
// stages still running, and how many connections those do not name.
func (proc *Process) destinationsLocked() ([]confine.EgressHost, int) {
	if proc.kind != processKindProgram {
		return proc.facts.MediatedNetwork(), proc.facts.Action.HostsOmitted()
	}
	network, omitted := slices.Clone(proc.program.network), proc.program.networkOmitted
	for _, lease := range proc.program.live {
		network = append(network, lease.ObservedHosts()...)
		omitted += lease.HostsOmitted()
	}
	return network, omitted
}

// GitTransports returns verified transport mediation observations recorded across stages.
func (c JobConfinement) GitTransports() []confine.GitTransportObservation {
	if c.stages == nil {
		return nil
	}
	var out []confine.GitTransportObservation
	for _, tr := range c.stages.transports {
		out = append(out, tr.Clone())
	}
	return out
}

// RefusalContext is what the job observed that attributes a denial.
func (c JobConfinement) RefusalContext(running bool, reason TerminationReason, settledProcesses int) confine.RefusalContext {
	return confine.RefusalContext{
		MediatedNetwork:        c.Network(),
		RemotePackageExecution: c.Report.RemotePackageExecution,
		Running:                running,
		TerminationReason:      string(reason),
		SettledProcesses:       settledProcesses,
		Refusals:               c.Refusals(),
		GitTransports:          c.GitTransports(),
	}
}

// MergedObservation adds to what the job's stages reported how its program ended.
func (c JobConfinement) MergedObservation(stamped confine.Observation) confine.Observation {
	if c.settled == nil {
		return stamped
	}
	return c.settled.Merge(stamped)
}

// confinementLocked captures proc's confinement. Callers hold the table lock.
func (proc *Process) confinementLocked() JobConfinement {
	if proc.kind != processKindProgram {
		return SpawnConfinement(proc.boundary, proc.facts)
	}
	stages := &programStages{
		settled:    proc.program.settled,
		network:    append([]confine.EgressHost(nil), proc.program.network...),
		transports: make([]confine.GitTransportObservation, len(proc.program.transports)),
	}
	for i, tr := range proc.program.transports {
		stages.transports[i] = tr.Clone()
	}
	for _, lease := range proc.program.live {
		stages.settled = stages.settled.Merge(lease.Refusals())
	}
	var settledCopy *confine.Observation
	if proc.settledObservation != nil {
		obs := proc.settledObservation.Merge(confine.Observation{Applied: proc.settledObservation.Applied})
		obs.Running = proc.running
		settledCopy = &obs
	}
	return JobConfinement{Boundary: proc.boundary, Report: proc.facts.Report, stages: stages, settled: settledCopy}
}

// AttachProgramStage counts an external stage's refusals toward the program
// job that launched it. settle records the stage's final reports once its
// process exits; until then the live lease is read. Only the first settle counts.
func (r *Registry) AttachProgramStage(ctx context.Context, sessionID, handle string, stage ProgramStage) (settle func(confine.SandboxRefusals, []confine.EgressHost, ...confine.GitTransportObservation)) {
	none := func(confine.SandboxRefusals, []confine.EgressHost, ...confine.GitTransportObservation) {}
	if r == nil {
		return none
	}
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil || proc.kind != processKindProgram {
		return none
	}
	r.jobs.mu.Lock()
	if !proc.running {
		r.jobs.mu.Unlock()
		return none
	}
	place := &stage.Folder
	proc.program.places = append(proc.program.places, place)
	leave := func() {
		if i := slices.Index(proc.program.places, place); i >= 0 {
			proc.program.places = slices.Delete(proc.program.places, i, i+1)
		}
	}
	if stage.Lease == nil {
		r.jobs.mu.Unlock()
		return func(confine.SandboxRefusals, []confine.EgressHost, ...confine.GitTransportObservation) {
			r.jobs.mu.Lock()
			defer r.jobs.mu.Unlock()
			leave()
		}
	}
	if !proc.boundary.Applied && stage.Boundary.Applied {
		proc.boundary, proc.facts.Report = stage.Boundary, stage.Report
	}
	proc.program.live = append(proc.program.live, stage.Lease)
	if id := stage.Lease.LineageID(); id != "" {
		proc.program.lineages = append(proc.program.lineages, id)
	}
	r.jobs.mu.Unlock()
	stage.Lease.OnRefusal(func() { r.Output.refusalObserved(ctx, proc) })
	// Refusals can arrive before the subscription.
	if len(stage.Lease.Refusals().Refusals) > 0 {
		r.Output.refusalObserved(ctx, proc)
	}
	return func(refusals confine.SandboxRefusals, network []confine.EgressHost, transports ...confine.GitTransportObservation) {
		r.jobs.mu.Lock()
		defer r.jobs.mu.Unlock()
		leave()
		i := slices.Index(proc.program.live, stage.Lease)
		if i < 0 {
			return
		}
		proc.program.live = slices.Delete(proc.program.live, i, i+1)
		proc.program.settled = proc.program.settled.Merge(refusals)
		proc.program.network = append(proc.program.network, network...)
		proc.program.networkOmitted += stage.Lease.HostsOmitted()
		for _, tr := range transports {
			proc.program.transports = append(proc.program.transports, tr.Clone())
		}
	}
}
