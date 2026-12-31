package command

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sshproxy"
	"github.com/lycaon/lycaon/internal/tools"
)

// sshLaunch accepts env's assignment form only when the kernel also
// identifies the refused process as ssh. Leave other wrappers untouched.
func sshLaunch(args, env []string, refusals confine.SandboxRefusals) ([]string, []string) {
	if len(args) > 0 && filepath.Base(args[0]) == "env" {
		if len(refusals.Refusals) == 0 || slices.ContainsFunc(refusals.Refusals, func(r confine.SandboxRefusal) bool {
			return filepath.Base(r.Process) != "ssh"
		}) {
			return nil, nil
		}
		args = args[1:]
		if len(args) > 0 && args[0] == "--" {
			args = args[1:]
		}
		env = slices.Clone(env)
		for len(args) > 0 {
			key, _, ok := strings.Cut(args[0], "=")
			if !ok || !argv.IsEnvIdentifier(key) {
				break
			}
			env = slices.DeleteFunc(env, func(entry string) bool { return strings.HasPrefix(entry, key+"=") })
			env = append(env, args[0])
			args = args[1:]
		}
	}
	if len(args) == 0 || filepath.Base(args[0]) != "ssh" {
		return nil, nil
	}
	return args, env
}

func evaluateDirectSSHStage(
	ctx context.Context,
	tctx tools.ToolContext,
	boundary confine.Boundary,
	commandLine string,
	argv []string,
	stageEnv []string,
	exitCode int,
	network []confine.EgressHost,
	refusals confine.SandboxRefusals,
) (confine.SandboxRefusals, []confine.SSHRecoveryObservation) {
	argv, stageEnv = sshLaunch(argv, stageEnv, refusals)
	if len(argv) == 0 || exitCode == 0 || ctx.Err() != nil {
		return refusals, nil
	}
	homeDir := lookupEnvValue(stageEnv, "HOME")
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	inv := sshproxy.ParseDirectSSHInvocation(argv, stageEnv, homeDir)

	// Pre-authentication transport refusals take precedence over SSH trust or signing recovery.
	brokerDenied := slices.ContainsFunc(network, func(h confine.EgressHost) bool {
		return !h.Allowed && !h.Inherited && strings.TrimSpace(h.Host) != ""
	})
	portDenied := slices.ContainsFunc(refusals.Refusals, func(r confine.SandboxRefusal) bool {
		return r.Recovery == confine.RecoverOutboundPort
	})
	if brokerDenied || portDenied {
		filtered, _ := filterSSHStageRefusals(refusals, inv.ExplicitIdentityFiles, inv.ExplicitConfigFile, "", "")
		return filtered, nil
	}

	if exitCode != 255 {
		filtered, _ := filterSSHStageRefusals(refusals, inv.ExplicitIdentityFiles, inv.ExplicitConfigFile, "", "")
		return filtered, nil
	}

	agentBound, _ := stageHasGrantedSSHSocket(inv.IdentityAgent, tctx.Socket.SocketGrants)
	readableExplicitKey := hasReadableExplicitIdentity(inv.ExplicitIdentityFiles, boundary)
	hostAgent := lookupEnvValue(stageEnv, "SSH_AUTH_SOCK")
	refusedSocket := firstRefusedSSHSocket(refusals, inv.IdentityAgent, hostAgent)

	blockedTrust := selectBlockedKnownHostsGrant(refusals, inv)
	if blockedTrust != "" && inv.StrictHostKeyChecking != "no" && inv.StrictHostKeyChecking != "off" {
		keepSocket := ""
		if !agentBound && !readableExplicitKey {
			keepSocket = refusedSocket
		}
		filtered, probed := filterSSHStageRefusals(refusals, inv.ExplicitIdentityFiles, inv.ExplicitConfigFile, blockedTrust, keepSocket)
		obs := confine.SSHRecoveryObservation{
			Stage:       commandLine,
			Client:      "ssh",
			Destination: inv.Destination,
			Cause:       confine.SSHFailureHostKeyUnreadable,
			TrustPath:   blockedTrust,
			ProbedPaths: probed,
		}
		if keepSocket != "" {
			ref, _ := confine.SocketEndpointReferences(keepSocket)
			obs.AgentSocket = keepSocket
			obs.AgentSocketRef = ref
		}
		return filtered, []confine.SSHRecoveryObservation{obs}
	}

	if refusedSocket != "" && !agentBound {
		filtered, probed := filterSSHStageRefusals(refusals, inv.ExplicitIdentityFiles, inv.ExplicitConfigFile, "", refusedSocket)
		ref, _ := confine.SocketEndpointReferences(refusedSocket)
		return filtered, []confine.SSHRecoveryObservation{{
			Stage:          commandLine,
			Client:         "ssh",
			Destination:    inv.Destination,
			Cause:          confine.SSHFailureAgentRequired,
			AgentSocket:    refusedSocket,
			AgentSocketRef: ref,
			ProbedPaths:    probed,
		}}
	}

	filtered, _ := filterSSHStageRefusals(refusals, inv.ExplicitIdentityFiles, inv.ExplicitConfigFile, "", "")
	return filtered, nil
}

func filterSSHStageRefusals(
	refusals confine.SandboxRefusals,
	explicitIdentityFiles []string,
	explicitConfigFile, keepTrustPath, keepSocketPath string,
) (confine.SandboxRefusals, []string) {
	keepTrust := canonicalPathOrClean(keepTrustPath)
	keepSocket := canonicalPathOrClean(keepSocketPath)
	explicitCfg := canonicalPathOrClean(explicitConfigFile)

	var kept []confine.SandboxRefusal
	var probed []string

	for _, r := range refusals.Refusals {
		switch r.Recovery {
		case confine.RecoverReadPath:
			cand := canonicalPathOrClean(firstNonEmptyStr(r.Grant, r.Target))
			if keepTrust != "" && cand == keepTrust {
				kept = append(kept, r)
				continue
			}
			if cand != "" && (cand == explicitCfg || slices.Contains(explicitIdentityFiles, cand)) {
				kept = append(kept, r)
				continue
			}
			if sshproxy.IsSSHClientReadProbe(cand) {
				if cand != "" && !slices.Contains(probed, cand) {
					probed = append(probed, cand)
				}
				continue
			}
			kept = append(kept, r)
		case confine.RecoverSocketPath:
			cand := canonicalPathOrClean(firstNonEmptyStr(r.Grant, r.Target))
			if keepSocket != "" && cand == keepSocket {
				kept = append(kept, r)
				continue
			}
			if cand != "" && !isSystemServiceSocket(cand) && !slices.Contains(probed, cand) {
				probed = append(probed, cand)
			}
		default:
			kept = append(kept, r)
		}
	}

	refusals.Refusals = kept
	return refusals, probed
}

func selectBlockedKnownHostsGrant(refusals confine.SandboxRefusals, inv sshproxy.DirectSSHInvocation) string {
	allKnown := append(slices.Clone(inv.UserKnownHostsFiles), inv.GlobalKnownHostsFiles...)
	for _, refusal := range refusals.Refusals {
		if refusal.Recovery != confine.RecoverReadPath {
			continue
		}
		candidate := canonicalPathOrClean(firstNonEmptyStr(refusal.Grant, refusal.Target))
		if candidate != "" && sshproxy.IsSSHTrustPath(candidate, allKnown) {
			return candidate
		}
	}
	return ""
}

func stageHasGrantedSSHSocket(identityAgent string, grants []confine.SocketGrant) (bool, string) {
	raw := strings.TrimSpace(identityAgent)
	if raw == "" || len(grants) == 0 {
		return false, ""
	}
	const prefix = "{{paintedwolf-socket:"
	const suffix = "}}"
	if !strings.HasPrefix(raw, prefix) || !strings.HasSuffix(raw, suffix) {
		return false, ""
	}
	body := strings.TrimPrefix(strings.TrimSuffix(raw, suffix), prefix)
	body = strings.TrimPrefix(body, "unix-url:")
	decoded, err := url.PathUnescape(body)
	if err != nil || decoded == "" {
		return false, ""
	}
	resolved := fspath.CanonicalPath(decoded)
	for _, g := range grants {
		if g.ApprovedPath == decoded || (resolved != "" && g.ResolvedPath == resolved) {
			return true, g.ApprovedPath
		}
	}
	return false, ""
}

func hasReadableExplicitIdentity(explicit []string, boundary confine.Boundary) bool {
	for _, idPath := range explicit {
		if info, err := os.Stat(idPath); err != nil || info.IsDir() {
			continue
		}
		if !boundary.Applied || boundary.Filesystem.Verdict(confine.AccessRead, idPath).Allowed {
			return true
		}
	}
	return false
}

func firstRefusedSSHSocket(refusals confine.SandboxRefusals, identityAgent, hostAgent string) string {
	var preferred []string
	for _, raw := range []string{identityAgent, hostAgent} {
		raw = strings.TrimSpace(raw)
		if raw == "" || raw == "none" || raw == "SSH_AUTH_SOCK" || strings.HasPrefix(raw, "{{paintedwolf-socket:") {
			continue
		}
		preferred = append(preferred, canonicalPathOrClean(raw))
	}
	for _, r := range refusals.Refusals {
		if r.Recovery != confine.RecoverSocketPath {
			continue
		}
		g := strings.TrimSpace(r.Grant)
		if g == "" {
			continue
		}
		if slices.Contains(preferred, canonicalPathOrClean(g)) {
			return g
		}
	}
	return ""
}

func isSystemServiceSocket(path string) bool {
	return strings.HasPrefix(path, "/run/systemd/") ||
		strings.HasPrefix(path, "/var/run/syslog")
}

func lookupEnvValue(entries []string, key string) string {
	for i := len(entries) - 1; i >= 0; i-- {
		k, v, ok := strings.Cut(entries[i], "=")
		if ok && k == key {
			return v
		}
	}
	return ""
}

func canonicalPathOrClean(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if c := fspath.CanonicalPath(p); c != "" {
		return c
	}
	return filepath.Clean(p)
}

func firstNonEmptyStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
