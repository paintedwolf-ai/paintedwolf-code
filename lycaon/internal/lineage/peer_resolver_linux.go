//go:build linux

package lineage

// SetPeerResolver installs or clears the fallback loopback peer resolver used
// under protected launch when the engine runs in a nested user namespace and
// brokered descendants run in the initial user namespace.
func SetPeerResolver(fn PeerResolver) {
	peerResolverMu.Lock()
	peerResolver = fn
	peerResolverMu.Unlock()
}
