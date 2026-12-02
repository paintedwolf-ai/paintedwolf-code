//go:build darwin

package confine

import (
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sandboxmark"
	"github.com/lycaon/lycaon/internal/socketref"
)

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
