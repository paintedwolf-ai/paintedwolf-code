package testutil

import (
	"os"
	"testing"
)

// EnvConfineRequired makes a host without confinement, mounts or process lineage
// fatal instead of a skip. Lanes whose hosts provide all of them set it, so a test
// that needs them cannot pass by covering nothing.
const EnvConfineRequired = "PW_CONFINE_REQUIRED"

// RequireConfinement skips the test where the host applies no confinement
// (confine.Available), and fails it where confinement was promised.
func RequireConfinement(t testing.TB, available bool) {
	t.Helper()
	requireCapability(t, available, "confinement")
}

// RequireMount skips the test where the host has no way to mount a view, and
// fails it where a mount was promised.
func RequireMount(t testing.TB, available bool) {
	t.Helper()
	requireCapability(t, available, "mounted view")
}

// RequireLineage skips the test where the host cannot observe process lineage
// (lineage.Supported), and fails it where lineage was promised.
func RequireLineage(t testing.TB, supported bool) {
	t.Helper()
	requireCapability(t, supported, "process lineage")
}

func requireCapability(t testing.TB, present bool, capability string) {
	t.Helper()
	if present {
		return
	}
	if os.Getenv(EnvConfineRequired) == "1" {
		t.Fatalf("this host provides no %s, but %s=1 promises it", capability, EnvConfineRequired)
		return
	}
	t.Skipf("this host provides no %s", capability)
}
