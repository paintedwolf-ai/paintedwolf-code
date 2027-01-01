package sessions

import (
	"context"
	"net/netip"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/endpointprobe"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/session"
)

// ownedLoopbackResolver rechecks current policy and the exact native listener.
// Confinement also requires this action's narrowed conditional admission; this
// observation never supplies an independent or persistent connect grant.
func ownedLoopbackResolver(provenance session.LoopbackProvenanceResolver, posture func(string) gate.Posture) confine.OwnedLoopbackResolver {
	return func(ctx context.Context, command confine.EgressCommand, endpoint netip.AddrPort) (string, bool) {
		if asksForOwnListener(posture, command.ProjectDir, endpoint.Port()) {
			return "", false
		}
		return session.ObserveOwnedSessionListener(ctx, provenance, command.SessionID, endpoint)
	}
}

// asksForOwnListener reports whether the project's rules want a person to allow
// even a connection to a listener that the session started.
func asksForOwnListener(posture func(string) gate.Posture, projectDir string, port uint16) bool {
	current := gate.DefaultPosture
	if posture != nil {
		current = posture(projectDir)
	}
	verdict, _ := gate.Evaluate(gate.Facts{Stage: gate.StagePreSpawn, Ran: gate.ProducerApprovalRequest, CapabilityWidening: &gate.CapabilityWidening{Axes: []string{gate.AxisLoopbackConnect}, Ports: []uint16{port}, SelfSpawned: true}}, current)
	return verdict == gate.Ask
}

// ObserveEndpoints connects the endpoint probes to the session's own listeners
// and the ports its chat may connect to.
func (r *Runtime) ObserveEndpoints(posture func(string) gate.Posture, screen func(context.Context, string) (string, error), changed func(projectID, sessionID string)) {
	if r.Endpoints == nil {
		return
	}
	r.Endpoints.Configure(endpointprobe.Config{
		Granted: func(reader endpointprobe.Reader) endpointprobe.Ports {
			granted, ports := r.SandboxLoopback.SessionPortsForProject(reader.RootSessionID, reader.ProjectID)
			return endpointprobe.Ports{All: granted && len(ports) == 0, Listed: ports}
		},
		Holder: func(ctx context.Context, reader endpointprobe.Reader, port uint16) endpointprobe.Holder {
			if r.loopbackProvenance == nil || asksForOwnListener(posture, reader.ProjectDir, port) || r.loopbackProvenance.HeldByOther(ctx, reader.SessionID, reader.ProjectDir, port) {
				return endpointprobe.HeldByOther
			}
			if owned, _ := r.loopbackProvenance.IsSessionOwned(ctx, reader.SessionID, reader.ProjectDir, port); owned {
				return endpointprobe.HeldByReader
			}
			return endpointprobe.HeldByNobody
		},
		Screen: screen, Changed: changed,
	})
}
