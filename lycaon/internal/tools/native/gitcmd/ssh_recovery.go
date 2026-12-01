package gitcmd

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/sshproxy"
)

type gitSSHLaunchInput struct {
	commandLine    string
	dest           string
	mediated       bool
	confinement    *confine.Confinement
	lease          *confine.ActionLease
	hasAgent       bool
	requestedAgent string
	exitCode       int
	failed         bool
	wroteStdout    bool
	transport      confine.GitTransportObservation
}

func evaluateGitSSHRecovery(ctx context.Context, in gitSSHLaunchInput) (*confine.SSHRecoveryObservation, []confine.SandboxRefusal, bool) {
	if !in.failed {
		return nil, nil, false
	}
	if in.mediated {
		return evaluateMediatedGitSSH(in)
	}
	return evaluateDirectGitSSH(ctx, in)
}

func evaluateMediatedGitSSH(in gitSSHLaunchInput) (*confine.SSHRecoveryObservation, []confine.SandboxRefusal, bool) {
	if in.transport.Cause.PreAuthFailure() {
		return nil, nil, true
	}
	if in.transport.Cause != confine.GitTransportCauseEstablished || len(in.transport.Attempts) == 0 {
		return nil, nil, true
	}
	last := in.transport.Attempts[len(in.transport.Attempts)-1]
	dest := firstString(last.Destination, in.dest)

	if !last.HostKeyAccepted && len(last.PresentedHostKey) > 0 {
		var files []string
		if in.confinement != nil {
			files = confine.MediatedKnownHostsFiles(*in.confinement)
		}
		key := sshproxy.ObserveKnownHostKey(files, last.Host, last.Port, last.PresentedHostKey)
		if key.PresentedType == "" {
			return nil, nil, true
		}
		cause := confine.SSHFailureHostKeyUnverified
		if key.KnownFingerprint != "" {
			cause = confine.SSHFailureHostKeyChanged
		}
		return &confine.SSHRecoveryObservation{
			Stage: in.commandLine, Client: "git", Destination: dest, Cause: cause,
			TrustPath: key.KnownFile, PresentedHostKeyType: key.PresentedType,
			PresentedHostKeyFingerprint: key.PresentedFingerprint, KnownHostKeyFingerprint: key.KnownFingerprint,
		}, nil, true
	}

	if !last.HostKeyAccepted {
		return nil, nil, true
	}

	if in.requestedAgent != "" && !in.hasAgent {
		ref, _ := confine.SocketEndpointReferences(in.requestedAgent)
		return &confine.SSHRecoveryObservation{
			Stage: in.commandLine, Client: "git", Destination: dest,
			Cause: confine.SSHFailureIdentitiesRequested, AgentSocket: in.requestedAgent, AgentSocketRef: ref,
		}, nil, true
	}
	return &confine.SSHRecoveryObservation{
		Stage: in.commandLine, Client: "git", Destination: dest, Cause: confine.SSHFailureRemoteOperation,
	}, nil, true
}

func evaluateDirectGitSSH(ctx context.Context, in gitSSHLaunchInput) (*confine.SSHRecoveryObservation, []confine.SandboxRefusal, bool) {
	if in.exitCode != 128 || in.wroteStdout || in.lease == nil {
		return nil, nil, true
	}
	refusals := in.lease.Refusals()
	if slices.ContainsFunc(refusals.Refusals, func(r confine.SandboxRefusal) bool {
		return r.Recovery == confine.RecoverOutboundPort
	}) {
		return nil, nil, true
	}
	var blockedTrust string
	for _, r := range refusals.Refusals {
		if r.Recovery == confine.RecoverReadPath && sshproxy.IsSSHTrustPath(firstString(r.Grant, r.Target), nil) {
			blockedTrust = firstString(r.Grant, r.Target)
			break
		}
	}
	if blockedTrust != "" {
		return &confine.SSHRecoveryObservation{
			Stage: in.commandLine, Client: "git", Destination: in.dest,
			Cause: confine.SSHFailureHostKeyUnreadable, TrustPath: blockedTrust,
		}, nil, true
	}
	if refusedSocket := leaseRefusedSSHSocket(ctx, in.lease); refusedSocket != "" && !in.hasAgent {
		return witnessedGitAgentRefusal(in.commandLine, in.dest, refusedSocket), nil, true
	}
	return nil, nil, true
}

func witnessedGitAgentRefusal(commandLine, destination, path string) *confine.SSHRecoveryObservation {
	ref, _ := confine.SocketEndpointReferences(path)
	return &confine.SSHRecoveryObservation{
		Stage: commandLine, Client: "git", Destination: destination,
		Cause: confine.SSHFailureAgentRequired, AgentSocket: path, AgentSocketRef: ref,
	}
}

func leaseRefusedSSHSocket(ctx context.Context, lease *confine.ActionLease) string {
	if lease == nil {
		return ""
	}
	hostAgent := strings.TrimSpace(gitexec.HostSSHAgentSocket(ctx))
	refusals := lease.Refusals().Refusals
	if hostAgent != "" {
		for _, r := range refusals {
			if r.Recovery == confine.RecoverSocketPath && filepath.Clean(strings.TrimSpace(r.Grant)) == filepath.Clean(hostAgent) {
				return strings.TrimSpace(r.Grant)
			}
		}
	}
	return ""
}

func firstString(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
