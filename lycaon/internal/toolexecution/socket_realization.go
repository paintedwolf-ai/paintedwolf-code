package toolexecution

import (
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/tools"
)

func sortedHostResourceIDs(states map[string]hostresources.State) []string {
	ids := make([]string, 0, len(states))
	for id := range states {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func realizationSocketTargets(resolution *hostresources.ActionResolution) []string {
	if resolution == nil {
		return nil
	}
	out := make([]string, 0, len(resolution.Connections.LocalServices))
	for _, service := range resolution.Connections.LocalServices {
		if target := strings.TrimSpace(service.Target); target != "" {
			out = append(out, target)
		}
	}
	return out
}

func (e *Capabilities) durableSocketGrants(projectID string) []confine.SocketGrant {
	if e == nil || e.durableSockets == nil {
		return nil
	}
	return e.durableSockets(projectID)
}

// ApprovedSockets are the paths a call in this chat could use without asking
// again, once it declares them.
func (e *Capabilities) ApprovedSockets(chatSessionID, projectID string, paths []string) []string {
	saved := e.durableSocketGrants(projectID)
	if e != nil && e.socketRuntime != nil {
		saved = append(slices.Clone(saved), e.socketRuntime.AppliedGrants(chatSessionID)...)
	}
	var approved []string
	for _, path := range paths {
		if slices.ContainsFunc(saved, func(grant confine.SocketGrant) bool {
			return path == grant.ApprovedPath || path == grant.ResolvedPath
		}) {
			approved = append(approved, path)
		}
	}
	return approved
}

func mergeAuthorizedWithOverlay(authorized, requested, overlay []confine.SocketGrant) []confine.SocketGrant {
	byPair := capabilitygrants.SocketGrantPairSet(overlay)
	out := append([]confine.SocketGrant(nil), authorized...)
	seen := capabilitygrants.SocketGrantPairSet(out)
	for _, req := range requested {
		key := capabilitygrants.SocketGrantPairKey(req)
		if _, ok := byPair[key]; !ok {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		out = append(out, req)
		seen[key] = struct{}{}
	}
	return out
}
