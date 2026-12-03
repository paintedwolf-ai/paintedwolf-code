//go:build linux

package confine

import (
	"testing"

	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
)

// SetHostResolversForTest replaces the resolvers a direct IP sandbox relays to.
func SetHostResolversForTest(t *testing.T, resolvers ...string) {
	t.Helper()
	previous := hostResolvers
	hostResolvers = func() []string { return resolvers }
	t.Cleanup(func() { hostResolvers = previous })
}

// CacheUnavailableBoundaryForTest models a failed probe until the test scope ends.
func CacheUnavailableBoundaryForTest(t *testing.T) {
	t.Helper()
	restoreLinuxCapabilities(t)
	setProbedLinuxCapabilities(linuxsandbox.Capabilities{
		Unavailable: []linuxsandbox.Unavailability{{Code: linuxsandbox.UnavailableUserNamespacesAppArmor}},
	})
}
