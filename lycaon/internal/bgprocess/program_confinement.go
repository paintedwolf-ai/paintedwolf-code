package bgprocess

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/osprocess"
)

// ProgramStage is the confinement of one external process a program job
// launched.
type ProgramStage struct {
	Boundary confine.Boundary
	Report   confine.Report
	Lease    StageLease
}

// StageEnd is what one external process of a program reports once it has ended.
type StageEnd struct {
	Refusals   confine.SandboxRefusals
	Network    []confine.EgressHost
	Transports []confine.GitTransportObservation
	// Programs holds the refusals of a process that did not succeed.
	Programs confine.ProgramRefusals
}

// StageLease is what a program job reads from a running stage's action lease.
type StageLease interface {
	Refusals() confine.SandboxRefusals
	// OnListening calls changed whenever a process of the stage may have begun to
	// listen on an approved port. complete says that no beginning goes unreported.
	OnListening(changed func()) (complete bool)
	// Listening are the approved ports on which its processes listen now. An error
	// says that they could not be read, which is not the same as none.
	Listening(ctx context.Context) ([]uint16, error)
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
	// Programs are its refused programs that did not succeed.
	Programs confine.ProgramRefusals
	// Listening are the approved ports its running stages listened on when it
	// was handed over.
	Listening []uint16
	// Lineages names each settled stage's launch, which may still have children.
	Lineages []string
	// Stays are the folders in which its processes work.
	Stays []*ProgramStay
}

// Settle records one stage that settled before the job existed. news says that
// its failure is one the program had not had before.
func (h *ProgramHistory) Settle(stage ProgramStage, end StageEnd) (news bool) {
	if !h.Boundary.Applied && stage.Boundary.Applied {
		h.Boundary, h.Report = stage.Boundary, stage.Report
	}
	h.Settled = h.Settled.Merge(end.Refusals)
	h.Network = append(h.Network, end.Network...)
	if stage.Lease != nil {
		h.NetworkOmitted += stage.Lease.HostsOmitted()
		if id := strings.TrimSpace(stage.Lease.LineageID()); id != "" {
			h.Lineages = append(h.Lineages, id)
		}
	}
	for _, transport := range end.Transports {
		h.GitTransports = append(h.GitTransports, transport.Clone())
	}
	known := h.Programs.Failed.Count()
	h.Programs = h.Programs.Merge(end.Programs)
	return h.Programs.Failed.Count() > known
}

// seed starts a program job from its history. The promoting call's result
// already told of the failures in it.
func (proc *Process) seed(history ProgramHistory) {
	proc.boundary, proc.facts.Report = history.Boundary, history.Report
	proc.program.settled = history.Settled
	proc.program.network = append([]confine.EgressHost(nil), history.Network...)
	proc.program.networkOmitted = history.NetworkOmitted
	for _, transport := range history.GitTransports {
		proc.program.transports = append(proc.program.transports, transport.Clone())
	}
	proc.program.stays = append(proc.program.stays, history.Stays...)
	proc.program.lineages = append(proc.program.lineages, history.Lineages...)
	proc.program.refused = history.Programs
	proc.program.passed = history.Programs.Failed.Count()
	proc.failuresTold.advance(proc.program.passed)
}

// programStages gathers a program job's stage confinement: live leases while
// their processes run, then each stage's settled reports.
type programStages struct {
	live []StageLease
	// stays holds where each running stage works.
	stays []*ProgramStay
	// lineages names every stage's launch, which can outlive the stage.
	lineages       []string
	settled        confine.SandboxRefusals
	network        []confine.EgressHost
	networkOmitted int
	transports     []confine.GitTransportObservation
	// refused are the refused programs that did not succeed.
	refused confine.ProgramRefusals
	// passed counts the failures in refused after which the program went on.
	passed int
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
	p.live, p.stays = nil, nil
}

// JobConfinement is a job's confinement facts captured at one moment. A pipeline
// job reads its own spawn; a program job reads the stages it launched.
type JobConfinement struct {
	Boundary confine.Boundary
	Report   confine.Report
	spawn    confine.SpawnFacts
	stages   *programStages
	settled  *confine.Observation
	// outputOpen is exec.PipelineResult.OutputLeftOpen of a job that has ended.
	outputOpen bool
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
func (c JobConfinement) RefusalContext(running bool, reason TerminationReason, settledProcesses osprocess.Ended) confine.RefusalContext {
	return confine.RefusalContext{
		MediatedNetwork:        c.Network(),
		RemotePackageExecution: c.Report.RemotePackageExecution,
		Running:                running,
		TerminationReason:      string(reason),
		SettledProcesses:       settledProcesses,
		OutputLeftOpen:         c.outputOpen,
		Refusals:               c.Refusals(),
		GitTransports:          c.GitTransports(),
		Programs:               c.Programs(),
	}
}

// Programs are the refused programs of a program job that did not succeed. It is
// nil for a job that spawned its own processes, which is judged as a whole.
func (c JobConfinement) Programs() *confine.ProgramRefusals {
	if c.stages == nil {
		return nil
	}
	return &c.stages.refused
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
		spawned := SpawnConfinement(proc.boundary, proc.facts)
		spawned.outputOpen = proc.outputLeftOpen
		return spawned
	}
	stages := &programStages{
		settled:    proc.program.settled,
		network:    append([]confine.EgressHost(nil), proc.program.network...),
		refused:    proc.program.refused,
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
// news says that the stage failed in a way the program had not had before.
func (r *Registry) AttachProgramStage(sessionID, handle string, stage ProgramStage) (settle func(StageEnd) (news bool)) {
	none := func(StageEnd) bool { return false }
	if r == nil {
		return none
	}
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil || proc.kind != processKindProgram || stage.Lease == nil {
		return none
	}
	r.jobs.mu.Lock()
	if !proc.running {
		r.jobs.mu.Unlock()
		return none
	}
	if !proc.boundary.Applied && stage.Boundary.Applied {
		proc.boundary, proc.facts.Report = stage.Boundary, stage.Report
	}
	proc.program.live = append(proc.program.live, stage.Lease)
	if id := stage.Lease.LineageID(); id != "" {
		proc.program.lineages = append(proc.program.lineages, id)
	}
	r.jobs.mu.Unlock()
	return func(end StageEnd) (news bool) {
		r.jobs.mu.Lock()
		defer r.jobs.mu.Unlock()
		i := slices.Index(proc.program.live, stage.Lease)
		if i < 0 {
			return false
		}
		proc.program.live = slices.Delete(proc.program.live, i, i+1)
		proc.program.settled = proc.program.settled.Merge(end.Refusals)
		proc.program.network = append(proc.program.network, end.Network...)
		proc.program.networkOmitted += stage.Lease.HostsOmitted()
		for _, tr := range end.Transports {
			proc.program.transports = append(proc.program.transports, tr.Clone())
		}
		known := proc.program.refused.Failed.Count()
		proc.program.refused = proc.program.refused.Merge(end.Programs)
		return proc.program.refused.Failed.Count() > known
	}
}
