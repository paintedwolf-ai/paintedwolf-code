package hostsyntax_test

import (
	"os"
	"os/exec"
	"testing"

	"github.com/lycaon/lycaon/internal/gitengine"
	"github.com/lycaon/lycaon/internal/hostsyntax/hostsyntaxtest"
)

func hostileNames() []string { return hostsyntaxtest.HostileNames() }

// missingConsumer skips an invariant whose real consumer is absent, except in
// native qualification, where a missing consumer fails the lane.
func missingConsumer(t *testing.T, name string, err error) {
	t.Helper()
	if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" {
		t.Fatalf("native qualification requires %s: %v", name, err)
	}
	t.Skipf("%s is unavailable on this host: %v", name, err)
}

func requireProgram(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		missingConsumer(t, name, err)
	}
	return path
}

// bundledGit is the git the product runs for bisect state and filters.
func bundledGit(t *testing.T) string {
	t.Helper()
	path, err := gitengine.BinaryPath()
	if err != nil {
		missingConsumer(t, "bundled git", err)
	}
	return path
}
