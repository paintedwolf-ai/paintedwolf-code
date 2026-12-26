//go:build darwin

package confine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sandboxmark"
	"github.com/lycaon/lycaon/internal/socketref"
)

// renderProfile is the Seatbelt profile on this platform, ending with the
// engine ownership mark and optional launch mark.
func renderProfile(c Confinement, markPath string) (string, error) {
	var paths sbplPathRuleWriter
	profile, err := renderSeatbeltProfile(c, socketref.Platform(), &paths)
	if err != nil {
		return "", err
	}
	root, err := configdir.Root()
	if err != nil {
		return "", err
	}
	markers := fspath.CanonicalPath(filepath.Join(root, sandboxmark.DirectoryName))
	profile.Source += "(deny file-write* " + paths.pathRule(sbplSubpath, markers) + ")\n"
	// Last, so no earlier deny overrides it.
	profile.Source += sandboxMarkerRule(sandboxmark.OwnPath(), &paths)
	profile.Source += sandboxMarkerRule(markPath, &paths)
	profile.Params = paths.params
	return profile.encode()
}

// sandboxMarkerRule admits only an individual read-only ownership marker.
func sandboxMarkerRule(path string, paths *sbplPathRuleWriter) string {
	if path == "" {
		return ""
	}
	return "(allow file-write-data " + paths.pathRule(sbplLiteral, path) + ")\n"
}

type sbplProfileWire struct {
	Source string                 `json:"source"`
	Params []linuxsandbox.RawPath `json:"params,omitempty"`
}

func (p sbplProfile) encode() (string, error) {
	raw, err := json.Marshal(sbplProfileWire{
		Source: p.Source,
		Params: linuxsandbox.RawPaths(p.Params),
	})
	if err != nil {
		return "", fmt.Errorf("encode seatbelt profile: %w", err)
	}
	return string(raw), nil
}

func decodeSBPLProfile(raw []byte) (sbplProfile, error) {
	var w sbplProfileWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return sbplProfile{}, fmt.Errorf("decode seatbelt profile: %w", err)
	}
	if w.Source == "" {
		return sbplProfile{}, fmt.Errorf("empty seatbelt profile source")
	}
	if len(w.Params)%2 != 0 {
		return sbplProfile{}, fmt.Errorf("odd seatbelt parameter count %d", len(w.Params))
	}
	return sbplProfile{
		Source: w.Source,
		Params: linuxsandbox.PlainPaths(w.Params),
	}, nil
}

// applyAndExec applies the profile to this process, confirms kernel membership,
// and replaces the process with the target.
func applyAndExec(profile []byte, resolved string, target []string) error {
	decoded, err := decodeSBPLProfile(profile)
	if err != nil {
		return err
	}
	if err := applySeatbelt(decoded); err != nil {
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

func (f *refusalFeed) setOwnSockets(own []OwnSocket) {
	if f == nil || len(own) == 0 {
		return
	}
	refs := make(map[string]string, len(own))
	for _, s := range own {
		if ref, _ := SocketEndpointReferences(s.Path); ref != "" {
			refs[s.Path] = ref
		}
	}
	f.mu.Lock()
	f.ownSockets = refs
	f.mu.Unlock()
}

func (f *refusalFeed) recordOwnSocketPeerRefusal(path string, reason socketref.PeerRefusalReason) {
	if f == nil || path == "" || reason == "" {
		return
	}
	key := refusalIdentity{operation: "network-outbound", target: path, peerRefusal: reason}
	f.mu.Lock()
	if i, seen := f.keys[key]; seen {
		if i >= 0 {
			f.refusals[i].Count++
		}
		f.mu.Unlock()
		return
	}
	if len(f.refusals) >= maxActionRefusals {
		if len(f.keys) < maxActionRefusals+maxOmittedRefusalKeys {
			f.keys[key] = -1
			f.omitted++
		}
		f.mu.Unlock()
		return
	}
	refusal := SandboxRefusal{
		Operation:   "network-outbound",
		Target:      path,
		Count:       1,
		Recovery:    RecoverSocketPath,
		Grant:       path,
		PeerRefusal: reason,
	}
	f.keys[key] = len(f.refusals)
	f.refusals = append(f.refusals, refusal)
	listeners := append([]func(){}, f.listeners...)
	f.mu.Unlock()
	for _, listen := range listeners {
		listen()
	}
}
