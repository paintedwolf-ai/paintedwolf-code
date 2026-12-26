//go:build darwin

package confine

import (
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
)

func writeNetworkRules(b *strings.Builder, paths *sbplPathRuleWriter, c Confinement) error {
	if c.Workspaces.SessionScratch != "" {
		root := fspath.CanonicalPath(c.Workspaces.SessionScratch)
		if root == "" || !filepath.IsAbs(root) || filepath.Dir(root) == root {
			return fmt.Errorf("invalid session scratch directory %q", c.Workspaces.SessionScratch)
		}
		b.WriteString("(allow network-bind network-inbound " + paths.pathRule(sbplSubpath, root) + ")\n")
	}
	for _, root := range reviewedSocketDirectories(c) {
		b.WriteString("(allow network-bind network-inbound " + paths.pathRule(sbplSubpath, root) + ")\n")
	}
	if c.Network == NetworkDirectIP || c.Browser {
		writeLocalListenRules(b)
	} else if c.LocalListen {
		writeListenGrantRules(b, c.LocalListenPorts)
	}
	// One fact carries local outbound authority and its port limits.
	if c.Network != NetworkDirectIP && c.LoopbackConnect {
		if ports := withoutViewListeners(c.LoopbackConnectPorts, c.View); len(c.LoopbackConnectPorts) == 0 || len(ports) > 0 {
			writeLoopbackConnectRules(b, ports)
		}
	}
	switch c.Network {
	case NetworkDirectIP:
		// Exact local sockets remain a separate capability.
		b.WriteString("(allow network-outbound (remote ip \"localhost:*\"))\n")
		writeDirectIPRules(b, c.DirectIPPermits)
		writeSystemResolverRule(b, paths)
	case NetworkProxyOnly:
		if err := writeMediatedProxyRules(b, c); err != nil {
			return err
		}
	case NetworkDeny:
		// Exact local socket grants are rendered below.
	}
	writeSocketGrantRules(b, paths, c)
	for _, path := range c.HostServicePaths {
		b.WriteString("(allow network-outbound " + paths.pathRule(sbplLiteral, path) + ")\n")
	}
	return nil
}

// writeLoopbackConnectRules grants outbound TCP/UDP to the specified local ports.
func writeLoopbackConnectRules(b *strings.Builder, ports []uint16) {
	if len(ports) == 0 {
		b.WriteString("(allow network-outbound (remote ip \"localhost:*\"))\n")
		return
	}
	for _, p := range ports {
		b.WriteString("(allow network-outbound (remote ip " + sbplString("localhost:"+strconv.Itoa(int(p))) + "))\n")
	}
}

// writeMediatedProxyRules grants only the action lease endpoints.
func writeMediatedProxyRules(b *strings.Builder, c Confinement) error {
	seen := map[string]struct{}{}
	for _, addr := range []string{c.ProxyAddr, c.SocksProxyAddr} {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			continue
		}
		host, portText, err := net.SplitHostPort(addr)
		if err != nil {
			return fmt.Errorf("invalid mediated proxy address %q: %w", addr, err)
		}
		ip := net.ParseIP(strings.Trim(host, "[]"))
		port, err := strconv.Atoi(portText)
		if ip == nil || !ip.IsLoopback() || err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("invalid mediated proxy endpoint %q", addr)
		}
		endpoint := "localhost:" + strconv.Itoa(port)
		if _, duplicate := seen[endpoint]; duplicate {
			continue
		}
		seen[endpoint] = struct{}{}
		b.WriteString("(allow network-outbound (remote tcp " + sbplString(endpoint) + "))\n")
	}
	if len(seen) == 0 {
		return fmt.Errorf("proxy-only confinement has no bound action endpoint")
	}
	return nil
}

// writeLocalListenRules grants the backend's host-local bind scope.
func writeLocalListenRules(b *strings.Builder) {
	b.WriteString("(allow network-bind (local ip \"localhost:*\"))\n")
	b.WriteString("(allow network-inbound (local ip \"localhost:*\"))\n")
}

// writeListenGrantRules narrows an approved listener by port.
func writeListenGrantRules(b *strings.Builder, ports []uint16) {
	if len(ports) == 0 {
		writeLocalListenRules(b)
		return
	}
	for _, p := range ports {
		endpoint := sbplString("localhost:" + strconv.Itoa(int(p)))
		b.WriteString("(allow network-bind (local ip " + endpoint + "))\n")
		b.WriteString("(allow network-inbound (local ip " + endpoint + "))\n")
	}
}

// writeDirectIPRules narrows direct IP by transport and port, not peer.
func writeDirectIPRules(b *strings.Builder, permits []DirectIPPermit) {
	if len(permits) == 0 {
		b.WriteString("(allow network-outbound (remote ip \"*:*\"))\n")
		return
	}
	b.WriteString("; direct IP narrowed to declared transports (host is not expressible in SBPL)\n")
	for _, p := range permits {
		port := strconv.Itoa(int(p.Port))
		b.WriteString("(allow network-outbound (remote " + p.Protocol + " " + sbplString("*:"+port) + "))\n")
	}
}

// writeSystemResolverRule enables names only for direct-IP egress.
func writeSystemResolverRule(b *strings.Builder, paths *sbplPathRuleWriter) {
	b.WriteString("; system resolver: names for direct IP, which already reaches any resolver\n")
	for _, path := range systemResolverSocketPaths {
		b.WriteString("(allow network-outbound " + paths.pathRule(sbplLiteral, path) + ")\n")
	}
}

func writeSocketGrantRules(b *strings.Builder, paths *sbplPathRuleWriter, c Confinement) {
	if len(c.SocketGrants) > 0 {
		b.WriteString("; exact AF_UNIX socket grants\n")
		for _, g := range c.SocketGrants {
			if len(c.socketEndpoints) == 0 {
				b.WriteString("(allow network-outbound " + paths.pathRule(sbplLiteral, g.ResolvedPath) + ")\n")
				continue
			}
			for _, network := range []string{"unix", "unixgram"} {
				path := fspath.CanonicalPath(c.socketEndpoints[socketEndpointKey(g.Binding, network)])
				b.WriteString("(allow network-outbound " + paths.pathRule(sbplLiteral, path) + ")\n")
			}
		}
	}
	if len(c.OwnSockets) > 0 {
		b.WriteString("; chat own AF_UNIX socket relays\n")
		for _, own := range c.OwnSockets {
			for _, network := range []string{"unix", "unixgram"} {
				path := fspath.CanonicalPath(c.socketEndpoints[socketEndpointKey(own.Binding, network)])
				if path != "" {
					b.WriteString("(allow network-outbound " + paths.pathRule(sbplLiteral, path) + ")\n")
				}
			}
		}
	}
}

// withoutViewListeners keeps a narrowed loopback grant from ever naming a view's listener.
func withoutViewListeners(ports []uint16, view ViewBoundary) []uint16 {
	return slices.DeleteFunc(slices.Clone(ports), func(port uint16) bool {
		return slices.Contains(view.DeniedLoopbackPorts, port)
	})
}

// writeViewListenerDenials follows every network allow, since the last matching rule decides. Under a
// loopback grant of every port (or direct IP) this does not hold: on macOS a port-level deny let
// about half of connections through. Only the default deny refuses them reliably, and there the
// server's per-view capability is what keeps a connected process out.
func writeViewListenerDenials(b *strings.Builder, view ViewBoundary, deny string) {
	for _, port := range view.DeniedLoopbackPorts {
		b.WriteString("(deny network-outbound (remote ip " + sbplString("localhost:"+strconv.Itoa(int(port))) + ")" + deny + ")\n")
	}
}
