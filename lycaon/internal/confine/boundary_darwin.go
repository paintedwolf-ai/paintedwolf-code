//go:build darwin

package confine

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sandboxmark"
	"github.com/lycaon/lycaon/internal/socketref"
)

// renderProfile is the Seatbelt profile on this platform, ending with the
// engine ownership mark.
func renderProfile(c Confinement) (string, error) {
	profile, err := renderSeatbeltProfile(c)
	if err != nil {
		return "", err
	}
	root, err := configdir.Root()
	if err != nil {
		return "", err
	}
	markers := fspath.CanonicalPath(filepath.Join(root, sandboxmark.DirectoryName))
	profile += "(deny file-write* (subpath " + sbplString(markers) + "))\n"
	// Last, so no earlier deny overrides it.
	return profile + sandboxMarkerRule(sandboxmark.OwnPath()), nil
}

// applyAndExec applies the profile to this process, confirms kernel membership,
// and replaces the process with the target.
func applyAndExec(profile []byte, resolved string, target []string) error {
	if err := applySeatbelt(string(profile)); err != nil {
		return err
	}
	if err := attestConfined(); err != nil {
		return err
	}
	if err := applyProcessAttributes(helperProcessAttributes); err != nil {
		return err
	}
	if helperPinnedReadyFDArg >= 0 {
		return execNativeTarget(resolved, target)
	}
	if err := syscall.Exec(resolved, target, os.Environ()); err != nil {
		return ClassifyExecError(resolved, err)
	}
	return nil
}

func ownSocketAllowedDirs(c Confinement) []string {
	var dirs []string
	if c.Workspaces.SessionScratch != "" {
		if root := fspath.CanonicalPath(c.Workspaces.SessionScratch); root != "" && filepath.IsAbs(root) && filepath.Dir(root) != root {
			dirs = append(dirs, root)
		}
	}
	for _, root := range reviewedSocketDirectories(c) {
		if !slices.Contains(dirs, root) {
			dirs = append(dirs, root)
		}
	}
	return dirs
}

func (l *ActionLease) bindOwnSockets(c *Confinement) {
	if c == nil || c.HostExecution {
		return
	}
	owner := sandboxmark.Owner{
		ProjectID: c.sessionSocketOwner.projectID,
		ChatID:    c.sessionSocketOwner.chatID,
	}
	if owner.ProjectID == "" || owner.ChatID == "" {
		return
	}
	allowedDirs := ownSocketAllowedDirs(*c)
	if len(allowedDirs) == 0 {
		return
	}
	candidates := sandboxmark.ListeningUnixSockets(owner)
	if len(candidates) == 0 {
		return
	}
	allowPeer := func(token [8]uint32) bool {
		return sandboxmark.AuditTokenMatchesOwner(token, owner)
	}
	seen := make(map[string]struct{}, len(candidates))
	var ownSockets []OwnSocket
	for _, raw := range candidates {
		canonical := fspath.CanonicalPath(raw)
		if canonical == "" || !filepath.IsAbs(canonical) || socketPathSyntaxReason(canonical) != "" {
			continue
		}
		if _, dup := seen[canonical]; dup {
			continue
		}
		dir := filepath.Dir(canonical)
		if !slices.ContainsFunc(allowedDirs, func(root string) bool { return PathAtOrUnder(dir, root) }) {
			continue
		}
		seen[canonical] = struct{}{}
		sockPath := canonical
		onRefusal := func(peerErr *socketref.PeerRefusalError) {
			if l.refusals != nil && peerErr != nil {
				l.refusals.recordOwnSocketPeerRefusal(sockPath, peerErr.Reason)
			}
		}
		leaseOwner, err := socketref.CaptureOwned(sockPath, allowPeer, onRefusal)
		if err != nil {
			continue
		}
		streamEndpoint, err := leaseOwner.Endpoint("unix")
		if err != nil {
			leaseOwner.Close()
			continue
		}
		dgramEndpoint, err := leaseOwner.Endpoint("unixgram")
		if err != nil {
			leaseOwner.Close()
			continue
		}
		if c.socketEndpoints == nil {
			c.socketEndpoints = make(map[string]string)
		}
		binding := leaseOwner.Binding()
		c.socketEndpoints[socketEndpointKey(binding, "unix")] = streamEndpoint
		c.socketEndpoints[socketEndpointKey(binding, "unixgram")] = dgramEndpoint
		l.socketOwners = append(l.socketOwners, leaseOwner)
		ownSockets = append(ownSockets, OwnSocket{Path: sockPath, Binding: binding})
	}
	c.OwnSockets = ownSockets
	if l.refusals != nil && len(ownSockets) > 0 {
		l.refusals.setOwnSockets(ownSockets)
	}
}
