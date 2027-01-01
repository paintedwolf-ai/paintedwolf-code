package confine

import (
	"cmp"
	"net"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/policycode"
)

// FailureAttribution identifies the resource named by a host observation; empty names none.
type FailureAttribution string

const AttributionSubject FailureAttribution = "subject"

// RefusalContext carries spawn facts needed for refusal guidance.
type RefusalContext struct {
	// MediatedNetwork includes allowed and denied broker observations.
	MediatedNetwork        []EgressHost
	RemotePackageExecution *RemotePackageExecutionBoundary
	// FailedStages are the invocation's failed stage command lines.
	FailedStages []string
	// CommandLine is the whole command line of the invocation.
	CommandLine string
	// Program is the executable of an invocation that runs one program.
	Program string
	// FailedExecutable is the argv[0] of a single failed stage.
	FailedExecutable string
	// SucceededStages are the command lines of stages that completed with exit 0.
	SucceededStages []string
	// Running reports an invocation observed before it ended.
	Running bool
	// RunningHandle names the session job of a running command; a terminal or parked
	// program has none.
	RunningHandle string
	// TerminationReason is the executor-observed terminal state, if known.
	TerminationReason string
	// SettledProcesses are the programs that the command had left running and that
	// the host ended.
	SettledProcesses osprocess.Ended
	// OutputLeftOpen says that a program the command left running still has the
	// command's output open.
	OutputLeftOpen bool
	// Refusals is what the kernel reported refusing the invocation.
	Refusals SandboxRefusals
	// Programs is set for a command that launched its programs one by one. A
	// command without it is judged as one program by FailedStages and
	// TerminationReason.
	Programs *ProgramRefusals
	// GitTransports carries host-evidenced transport outcomes for network Git executions.
	GitTransports []GitTransportObservation
	// SSHRecoveries carries evidenced SSH trust and signing observations per SSH stage.
	SSHRecoveries []SSHRecoveryObservation
}

// ProgramRefusals are a command's refused programs by how they ended.
type ProgramRefusals struct{ Failed, Stopped RefusedPrograms }

// ProgramRefusals are the refused programs this observation tells of.
func (o Observation) ProgramRefusals() ProgramRefusals {
	return ProgramRefusals{Failed: o.RefusedFailed, Stopped: o.RefusedStopped}
}

// Merge joins more refused programs of the same command.
func (p ProgramRefusals) Merge(other ProgramRefusals) ProgramRefusals {
	return ProgramRefusals{Failed: p.Failed.Merge(other.Failed), Stopped: p.Stopped.Merge(other.Stopped)}
}

// programRefusals keeps what one program was refused if it failed or was stopped.
func (c RefusalContext) programRefusals() ProgramRefusals {
	switch {
	case c.Programs != nil:
		return *c.Programs
	case c.Running:
		return ProgramRefusals{}
	case len(c.FailedStages) > 0:
		return ProgramRefusals{Failed: refusedProgram(cmp.Or(c.Program, c.FailedExecutable), strings.Join(c.FailedStages, " | "), c.Refusals)}
	case c.TerminationReason != "" && c.TerminationReason != TerminationExited:
		return ProgramRefusals{Stopped: refusedProgram(c.Program, c.CommandLine, c.Refusals)}
	}
	return ProgramRefusals{}
}

// StampedRefusal combines denial guidance and observations.
type StampedRefusal struct {
	Attribution   FailureAttribution
	GuidanceCodes []policycode.Code
	Observation   Observation
}

// StampRefusal records and logs denials the kernel and the host's egress broker observed.
func StampRefusal(tool, sessionID string, b Boundary, context RefusalContext) StampedRefusal {
	out := AttributeRefusal(b, context)
	if !out.Observation.Applied {
		return out
	}
	if len(context.Refusals.Refusals) > 0 {
		logSandboxRefusals(tool, sessionID, context.Refusals)
	}
	if out.Attribution != "" {
		logRefusal(tool, sessionID, out.Observation)
	}
	return out
}

// AttributeRefusal derives a denial's attribution from its observations. It
// records nothing, so a read may call it.
func AttributeRefusal(b Boundary, context RefusalContext) StampedRefusal {
	out := StampedRefusal{Observation: Observation{Applied: b.Applied, Settled: settledBy(b.Applied, context.TerminationReason, context.SettledProcesses), OutputLeftOpen: context.OutputLeftOpen}}
	if !b.Applied {
		return out
	}
	out.Observation.Network = b.Network.Name()
	out.Observation.FailedStages = append([]string(nil), context.FailedStages...)
	out.Observation.SucceededStages = append([]string(nil), context.SucceededStages...)
	out.Observation.Running = context.Running
	out.Observation.RunningHandle = context.RunningHandle
	out.Observation.TerminationReason = context.TerminationReason
	out.Observation.Refusals = context.Refusals
	programs := context.programRefusals()
	out.Observation.RefusedFailed, out.Observation.RefusedStopped = programs.Failed, programs.Stopped
	if context.FailedExecutable != "" && len(context.FailedStages) == 1 && !context.Running {
		reader := filepath.Base(context.FailedExecutable)
		for _, refusal := range context.Refusals.Refusals {
			if refusal.Recovery == RecoverCredentialStore && (refusal.Process == "" || filepath.Base(refusal.Process) == reader) {
				out.Observation.FailedCredentialReaders = []string{reader}
				break
			}
		}
	}
	if len(context.GitTransports) > 0 {
		out.Observation.GitTransports = make([]GitTransportObservation, len(context.GitTransports))
		for i, tr := range context.GitTransports {
			out.Observation.GitTransports[i] = tr.Clone()
		}
	}
	if len(context.SSHRecoveries) > 0 {
		out.Observation.SSHRecoveries = make([]SSHRecoveryObservation, len(context.SSHRecoveries))
		for i, sr := range context.SSHRecoveries {
			out.Observation.SSHRecoveries[i] = sr.Clone()
		}
	}
	if b.SocksProxyEnv {
		out.Observation.add(SignalSocksProxy)
	}
	if stampRemotePackageDestination(context, &out) {
		return out
	}
	for _, host := range context.MediatedNetwork {
		if host.Allowed || host.Inherited || strings.TrimSpace(host.Host) == "" {
			continue
		}
		out.Attribution = AttributionSubject
		out.GuidanceCodes = []policycode.Code{policycode.SandboxBoundaryRefused}
		out.Observation.add(SignalBoundaryRefused)
		out.Observation.Destination = deniedDestination(host)
		out.Observation.Port = int(host.Port)
		break
	}
	return out
}

func stampRemotePackageDestination(context RefusalContext, out *StampedRefusal) bool {
	if out == nil || context.RemotePackageExecution == nil {
		return false
	}
	destination := deniedUndeclaredDestination(
		context.MediatedNetwork, context.RemotePackageExecution.AllowedHosts,
	)
	if destination == "" {
		return false
	}
	out.Attribution = AttributionSubject
	out.Observation.add(SignalBoundaryRefused)
	out.Observation.add(SignalRemotePackageDestinationDenied)
	out.Observation.DenialSubject = DenialSubjectPackageHost
	out.Observation.Destination = destination
	out.GuidanceCodes = []policycode.Code{policycode.RemotePackageExecutionDestinationDenied}
	return true
}

func deniedUndeclaredDestination(network []EgressHost, allowedHosts []string) string {
	allowed := map[string]struct{}{}
	for _, host := range NormalizeDeclaredHosts(allowedHosts) {
		allowed[host] = struct{}{}
	}
	for _, host := range network {
		if host.Allowed || host.Inherited || strings.TrimSpace(host.Host) == "" {
			continue
		}
		hostname := strings.ToLower(strings.TrimSpace(host.Host))
		if _, reviewed := allowed[hostname]; reviewed {
			continue
		}
		return deniedDestination(host)
	}
	return ""
}

func deniedDestination(host EgressHost) string {
	hostname := strings.ToLower(strings.TrimSpace(host.Host))
	if host.Port != 0 && host.Port != 443 && host.Port != 80 {
		return net.JoinHostPort(hostname, strconv.Itoa(int(host.Port)))
	}
	return hostname
}
